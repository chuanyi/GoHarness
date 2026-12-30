package fs

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go-harness/core/attachment"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// read_image (dsh tool-fs/src/read-image.ts): commit a PNG/JPEG/WebP/GIF
// file to the attachment store and return the image itself. Every gate
// that can refuse without reading the file runs first, so a refusal never
// leaves a partial read or an attachment write behind.

var readImageParams = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
	`"file_path":{"type":"string","description":"Path to the image file, resolved by the filesystem backend."}},` +
	`"required":["file_path"]}`))

const readImageDescription = "Read a PNG/JPEG/WebP/GIF file and return the image itself. " +
	"Large images are downscaled automatically; do not install image libraries or create thumbnails to inspect an image."

// imageExtensions are the extensions read_image accepts; the store's full
// decode stays authoritative.
var imageExtensions = map[string]attachment.MIME{
	".png":  attachment.MimePNG,
	".jpg":  attachment.MimeJPEG,
	".jpeg": attachment.MimeJPEG,
	".webp": attachment.MimeWebP,
	".gif":  attachment.MimeGIF,
}

// imageRouteHooks resolve what read_image needs beyond the filesystem: the
// optional attachment store and the calling route's declared modalities.
type imageRouteHooks struct {
	images func() attachment.ImageSaver
	// route returns the calling agent's latest routed provider/model.
	route func(agentID string) (provider, model string, ok bool)
	// modelInfo resolves one exact route's metadata; nil when no llm
	// service is mounted.
	modelInfo func(ctx context.Context, provider, model string) (llm.ResolvedModelInfo, error)
}

// sniffImageMediaType is dsh sniffImageMediaType.
func sniffImageMediaType(data []byte) attachment.MIME {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return attachment.MimePNG
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return attachment.MimeJPEG
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return attachment.MimeGIF
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return attachment.MimeWebP
	}
	return ""
}

type imageReadValue struct {
	Path  string                        `json:"path"`
	Image attachment.ImageAttachmentRef `json:"image"`
}

// formatImageReadOutput is dsh formatImageReadOutput.
func formatImageReadOutput(displayPath string, img attachment.ImageAttachmentRef) string {
	scaled := ""
	if od := img.OriginalDimensions; od != nil && img.Width > 0 && img.Height > 0 {
		x := fmt.Sprintf("%.2f", float64(od.Width)/float64(img.Width))
		y := fmt.Sprintf("%.2f", float64(od.Height)/float64(img.Height))
		advice := "multiply coordinates by " + x
		if x != y {
			advice = fmt.Sprintf("multiply x coordinates by %s and y coordinates by %s", x, y)
		}
		scaled = fmt.Sprintf(" (downscaled from %dx%d px; %s to locate features in the original file)", od.Width, od.Height, advice)
	}
	return fmt.Sprintf("<path>%s</path>\n<type>image</type>\n<content>\n%s image, %dx%d px, %d bytes%s\n</content>",
		displayPath, img.MediaType, img.Width, img.Height, img.Bytes, scaled)
}

var sixteenBitPNG = regexp.MustCompile(`(?i)16-bit PNG`)

func readImageTool(l *Local, h fileToolHooks, ih imageRouteHooks) *tools.ToolDefinition {
	return &tools.ToolDefinition{
		Name:            "read_image",
		Description:     readImageDescription,
		Parameters:      readImageParams,
		ConcurrencySafe: true, // content-addressed writes are idempotent
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			filePath, _ := argObject(args)["file_path"].(string)
			if strings.TrimSpace(filePath) == "" {
				return nil, fmt.Errorf("file_path must be a non-empty string")
			}
			ext := strings.ToLower(filepath.Ext(filePath))
			declared := imageExtensions[ext]
			if declared == "" && ext != "" {
				return nil, fmt.Errorf("cannot read %q: the %s extension does not declare a supported image format; read_image accepts PNG/JPEG/WebP/GIF files, including extension-less files in those formats", filePath, ext)
			}
			var images attachment.ImageSaver
			if ih.images != nil {
				images = ih.images()
			}
			if images == nil {
				return nil, fmt.Errorf("cannot read %q as an image: no attachment service is mounted", filePath)
			}
			limits := images.ImageLimits()
			accepts := func(m attachment.MIME, display string) error {
				for _, t := range limits.MediaTypes {
					if t == m {
						return nil
					}
				}
				return fmt.Errorf("cannot read %q: %s images are not accepted by this deployment", display, m)
			}
			if declared != "" {
				if err := accepts(declared, filePath); err != nil {
					return nil, err
				}
			}
			if err := assertImageCapableRoute(ctx, ih, rc.AgentID, filePath); err != nil {
				return nil, err
			}

			call := l.ForCall(rc)
			target, err := call.Resolve(filePath)
			if err != nil {
				ro, ok := readOnlyTarget(filePath)
				if !ok {
					return nil, err
				}
				target = ro
			}
			info, err := statRegularFile(target.TargetKey, target.DisplayPath, "read")
			if err != nil {
				return nil, err
			}
			// One image per result message: the per-message aggregate
			// bound applies beside the per-image bound.
			byteCap := int64(min(limits.MaxImageBytes, limits.MaxMessageImageBytes))
			if info.Size() > byteCap {
				return nil, errFs(CodeFsTooLarge, fmt.Sprintf("cannot read %q: %d bytes exceeds the %d-byte limit", target.DisplayPath, info.Size(), byteCap), nil)
			}
			data, err := readCapped(target.TargetKey, byteCap)
			if err != nil {
				if err == errContentTooLarge {
					return nil, errFs(CodeFsTooLarge, fmt.Sprintf("cannot read %q: content exceeds the %d-byte limit", target.DisplayPath, byteCap), nil)
				}
				return nil, err
			}
			mediaType := declared
			if mediaType == "" {
				mediaType = sniffImageMediaType(data)
			}
			if mediaType == "" {
				return nil, fmt.Errorf("cannot read %q: the file content is not a supported image format; read_image accepts PNG/JPEG/WebP/GIF", target.DisplayPath)
			}
			if declared == "" {
				if err := accepts(mediaType, target.DisplayPath); err != nil {
					return nil, err
				}
			}
			// Commit before returning: the image block must reference a
			// durably stored object when tool/result is appended.
			ref, err := images.SaveImage(ctx, attachment.SaveImageInput{Data: data, MediaType: mediaType, Name: filepath.Base(target.DisplayPath)})
			if err != nil {
				return nil, saveImageError(err, target.DisplayPath, ext, mediaType, declared != "", limits)
			}
			h.emitObserved(target, FsObservation{Kind: ObservationPresent, Version: statVersion(info)}, rc.AgentID)
			return toValue(imageReadValue{Path: target.DisplayPath, Image: ref})
		},
		Render: func(_, value losslessjson.Value) ([]llm.ContentBlock, error) {
			v, err := decodeValue[imageReadValue](value)
			if err != nil {
				return nil, err
			}
			ref := llm.ImageAttachmentRef{
				AttachmentID: v.Image.AttachmentID,
				MediaType:    string(v.Image.MediaType),
				Bytes:        v.Image.Bytes,
				Width:        v.Image.Width,
				Height:       v.Image.Height,
				Name:         v.Image.Name,
			}
			if od := v.Image.OriginalDimensions; od != nil {
				ref.OriginalDimensions = &llm.ImageDimensions{Width: od.Width, Height: od.Height}
			}
			return []llm.ContentBlock{
				llm.NewTextBlock(formatImageReadOutput(v.Path, v.Image)),
				llm.NewImageBlock(ref),
			}, nil
		},
		// Only the resolved path: the settled content already carries the
		// image block with its complete reference (dsh presentationMeta).
		PresentationMeta: func(_, value losslessjson.Value) losslessjson.Value {
			v, err := decodeValue[imageReadValue](value)
			if err != nil {
				return nil
			}
			return map[string]any{"path": v.Path}
		},
	}
}

// assertImageCapableRoute is dsh assertImageCapableRoute: the exact
// calling route must declare image input; an unresolvable route refuses.
func assertImageCapableRoute(ctx context.Context, ih imageRouteHooks, agentID, requestedPath string) error {
	var provider, model string
	ok := false
	if ih.route != nil {
		provider, model, ok = ih.route(agentID)
	}
	if !ok || provider == "" || model == "" || ih.modelInfo == nil {
		return fmt.Errorf("cannot read %q as an image: the current model route could not be resolved", requestedPath)
	}
	info, err := ih.modelInfo(ctx, provider, model)
	if err != nil {
		return err
	}
	for _, m := range info.InputModalities {
		if m == llm.ModalityImage {
			return nil
		}
	}
	return fmt.Errorf("cannot read %q as an image: model %q does not declare image input; switch to an image-capable model to read images", requestedPath, model)
}

// saveImageError maps store refusals to dsh's recoverable tool errors.
func saveImageError(err error, display, ext string, mediaType attachment.MIME, declared bool, limits attachment.ImageLimits) error {
	switch attachment.AttachmentErrorCode(err) {
	case attachment.CodeImageDimensionTooLarge:
		return fmt.Errorf("cannot read %q: at least one image side exceeds the %dpx limit; downscale the image and read the smaller copy: %w", display, limits.MaxImageDimension, err)
	case attachment.CodeImageTooManyPixels:
		return fmt.Errorf("cannot read %q: the image exceeds the %d-pixel decoded-size limit; downscale the image and read the smaller copy: %w", display, limits.MaxImagePixels, err)
	case attachment.CodeImageTooLarge:
		return fmt.Errorf("cannot read %q: the image cannot be stored within the deployment's byte limits; downscale the image and read the smaller copy: %w", display, err)
	case attachment.CodeAttachmentWriteFailed:
		if sixteenBitPNG.MatchString(err.Error()) {
			return fmt.Errorf("cannot read %q: the 16-bit PNG could not be converted to the normalized 8-bit sRGB form; convert it to an 8-bit PNG/JPEG/WebP and retry: %w", display, err)
		}
	case attachment.CodeInvalidImage:
		if !declared {
			return fmt.Errorf("cannot read %q: the bytes do not decode as a supported PNG/JPEG/WebP/GIF image; the file may be truncated or corrupt: %w", display, err)
		}
	case attachment.CodeImageTypeMismatch:
		if !declared {
			return fmt.Errorf("cannot read %q: the file signature claims %s, but the bytes decode as a different image format; the file may be corrupt: %w", display, mediaType, err)
		}
		return fmt.Errorf("cannot read %q: the %s extension declares %s, but the bytes use a different image format; rename the file to match its actual format if it is PNG/JPEG/WebP/GIF, or convert it to one of those formats: %w", display, ext, mediaType, err)
	}
	return err
}

var errContentTooLarge = fmt.Errorf("content exceeds limit")

// readCapped reads a file, failing once it grows past maxBytes.
func readCapped(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errContentTooLarge
	}
	return data, nil
}
