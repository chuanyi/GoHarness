package attachmentlocal

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // register the GIF decoder
	"image/jpeg"
	"image/png"
	"math"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // register the WebP decoder

	"go-harness/core/attachment"
)

// Normalization policy defaults (dsh attachment-local
// DEFAULT_NORMALIZED_IMAGE_*): the stored image is bounded to a total
// pixel budget, a long-edge cap and an encoded-byte target.
const (
	defaultNormalizedMaxPixels    = 2048 * 2048
	defaultNormalizedMaxDimension = 8192
	defaultNormalizedMaxBytes     = 4 * 1024 * 1024
)

// jpegQualities is the dsh encoding ladder (IMAGE_ENCODING_QUALITIES).
var jpegQualities = []int{85, 75, 60}

type normalizationPolicy struct {
	maxPixels, maxDimension, maxBytes int
}

func defaultPolicy() normalizationPolicy {
	return normalizationPolicy{defaultNormalizedMaxPixels, defaultNormalizedMaxDimension, defaultNormalizedMaxBytes}
}

// ImageLimits reports the admission limits (dsh AttachmentStore.imageLimits).
func (s *LocalStore) ImageLimits() attachment.ImageLimits {
	return attachment.DefaultImageLimits()
}

// detectedImage is what one header scan of the source tells us (dsh
// DetectedImage): format, raw and orientation-applied size, and whether
// the bytes can pass through unchanged.
type detectedImage struct {
	mediaType   attachment.MIME
	width       int // orientation-applied
	height      int
	orientation int  // EXIF orientation 1..8 (1 = none)
	animated    bool // multi-frame GIF/WebP
	metadata    bool // EXIF/ICC/XMP/text chunks present
	clean8sRGB  bool // single 8-bit sRGB(A) raster a model can take verbatim
}

// SaveImage validates, normalizes and commits one image (dsh
// LocalAttachmentStore.saveImage). A clean source inside every limit is
// stored byte-identically; otherwise it is decoded, oriented, resized to
// the normalization budget and re-encoded. Go deviation: an image with
// transparency re-encodes as PNG (dsh: lossy WebP, which has no pure-Go
// encoder); color profiles are dropped rather than converted.
func (s *LocalStore) SaveImage(_ context.Context, in attachment.SaveImageInput) (attachment.ImageAttachmentRef, error) {
	limits := s.ImageLimits()
	if !mediaAllowed(limits, in.MediaType) {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeUnsupportedImageType,
			fmt.Sprintf("Unsupported image media type %q.", in.MediaType), nil)
	}
	if len(in.Data) > limits.MaxImageBytes {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeImageTooLarge,
			fmt.Sprintf("Image is %d bytes; the limit is %d bytes.", len(in.Data), limits.MaxImageBytes), nil)
	}
	det, err := detectImage(in.Data)
	if err != nil {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeInvalidImage,
			"Image bytes do not decode as a supported PNG/JPEG/WebP/GIF image.", err)
	}
	if det.mediaType != in.MediaType {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeImageTypeMismatch,
			fmt.Sprintf("Image declared as %s decodes as %s.", in.MediaType, det.mediaType), nil)
	}
	if det.width > limits.MaxImageDimension || det.height > limits.MaxImageDimension {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeImageDimensionTooLarge,
			fmt.Sprintf("Image is %dx%d; each side must be at most %d px.", det.width, det.height, limits.MaxImageDimension), nil)
	}
	if det.width*det.height > limits.MaxImagePixels {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeImageTooManyPixels,
			fmt.Sprintf("Image has %d pixels; the limit is %d.", det.width*det.height, limits.MaxImagePixels), nil)
	}
	norm, err := normalizeImage(in.Data, det, defaultPolicy())
	if err != nil {
		return attachment.ImageAttachmentRef{}, err
	}
	stored, err := s.putRaw(norm.data, norm.mediaType)
	if err != nil {
		return attachment.ImageAttachmentRef{}, attachment.NewAttachmentError(attachment.CodeAttachmentWriteFailed, err.Error(), err)
	}
	ref := attachment.ImageAttachmentRef{
		AttachmentID: stored.ID,
		MediaType:    norm.mediaType,
		Bytes:        len(norm.data),
		Width:        norm.width,
		Height:       norm.height,
		Name:         in.Name,
	}
	if norm.width != det.width || norm.height != det.height {
		ref.OriginalDimensions = &struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		}{det.width, det.height}
	}
	return ref, nil
}

func mediaAllowed(l attachment.ImageLimits, m attachment.MIME) bool {
	for _, t := range l.MediaTypes {
		if t == m {
			return true
		}
	}
	return false
}

type normalizedImage struct {
	data          []byte
	mediaType     attachment.MIME
	width, height int
}

// canPassThrough mirrors dsh canPassThroughNormalization.
func canPassThrough(det detectedImage, size int, p normalizationPolicy) bool {
	return det.mediaType != attachment.MimeGIF && !det.animated && !det.metadata &&
		det.clean8sRGB && det.orientation == 1 && size <= p.maxBytes &&
		det.width*det.height <= p.maxPixels && max(det.width, det.height) <= p.maxDimension
}

// normalizeImage produces the stored provider-independent form (dsh
// normalizeImage).
func normalizeImage(data []byte, det detectedImage, p normalizationPolicy) (normalizedImage, error) {
	if canPassThrough(det, len(data), p) {
		return normalizedImage{data, det.mediaType, det.width, det.height}, nil
	}
	fail := func(err error) (normalizedImage, error) {
		return normalizedImage{}, attachment.NewAttachmentError(attachment.CodeAttachmentWriteFailed,
			fmt.Sprintf("The %s image could not be converted to the normalized 8-bit sRGB form.", det.mediaType), err)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return fail(err)
	}
	oriented := orient(src, det.orientation)
	w, h := initialDimensions(det.width, det.height, p)
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if w == oriented.Bounds().Dx() && h == oriented.Bounds().Dy() {
		draw.Draw(dst, dst.Bounds(), oriented, oriented.Bounds().Min, draw.Src)
	} else {
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), oriented, oriented.Bounds(), xdraw.Src, nil)
	}
	var candidates []normalizedImage
	if dst.Opaque() {
		for _, q := range jpegQualities {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: q}); err != nil {
				return fail(err)
			}
			c := normalizedImage{buf.Bytes(), attachment.MimeJPEG, w, h}
			if len(c.data) <= p.maxBytes {
				return verifyNormalized(c, fail)
			}
			candidates = append(candidates, c)
		}
	} else {
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, dst); err != nil {
			return fail(err)
		}
		candidates = append(candidates, normalizedImage{buf.Bytes(), attachment.MimePNG, w, h})
	}
	// Every ladder step exceeded the byte target: keep the smallest; the
	// route transmitting the bytes enforces provider caps.
	smallest := candidates[0]
	for _, c := range candidates[1:] {
		if len(c.data) < len(smallest.data) {
			smallest = c
		}
	}
	return verifyNormalized(smallest, fail)
}

func verifyNormalized(n normalizedImage, fail func(error) (normalizedImage, error)) (normalizedImage, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(n.data))
	if err != nil || mimeOfFormat(format) != n.mediaType || cfg.Width != n.width || cfg.Height != n.height {
		return fail(fmt.Errorf("normalized output does not match its facts"))
	}
	return n, nil
}

// initialDimensions mirrors dsh: the total-pixel budget first
// (requestImageDimensions), then the long-edge cap, aspect preserved.
func initialDimensions(width, height int, p normalizationPolicy) (int, int) {
	w, h := budgetDimensions(width, height, p.maxPixels)
	if long := max(w, h); long > p.maxDimension {
		scale := float64(p.maxDimension) / float64(long)
		w = max(1, int(math.Floor(float64(w)*scale)))
		h = max(1, int(math.Floor(float64(h)*scale)))
	}
	return w, h
}

// budgetDimensions is dsh requestImageDimensions.
func budgetDimensions(width, height, maxPixels int) (int, int) {
	scale := math.Min(1, math.Sqrt(float64(maxPixels)/float64(width*height)))
	if scale == 1 {
		return width, height
	}
	round := func(v float64) int { return max(1, int(math.Floor(v+0.5))) }
	if width >= height {
		pw := max(1, int(math.Floor(float64(width)*scale)))
		ph := round(float64(pw) * float64(height) / float64(width))
		for pw*ph > maxPixels && pw > 1 {
			pw--
			ph = round(float64(pw) * float64(height) / float64(width))
		}
		return pw, ph
	}
	ph := max(1, int(math.Floor(float64(height)*scale)))
	pw := round(float64(ph) * float64(width) / float64(height))
	for pw*ph > maxPixels && ph > 1 {
		ph--
		pw = round(float64(ph) * float64(width) / float64(height))
	}
	return pw, ph
}

func mimeOfFormat(format string) attachment.MIME {
	switch format {
	case "png":
		return attachment.MimePNG
	case "jpeg":
		return attachment.MimeJPEG
	case "gif":
		return attachment.MimeGIF
	case "webp":
		return attachment.MimeWebP
	}
	return ""
}

// detectImage reads the header facts of one source.
func detectImage(data []byte) (detectedImage, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return detectedImage{}, err
	}
	det := detectedImage{mediaType: mimeOfFormat(format), width: cfg.Width, height: cfg.Height, orientation: 1}
	if det.mediaType == "" {
		return detectedImage{}, fmt.Errorf("unsupported image format %q", format)
	}
	switch det.mediaType {
	case attachment.MimePNG:
		scanPNG(data, &det)
	case attachment.MimeJPEG:
		scanJPEG(data, &det)
		det.clean8sRGB = cfg.ColorModel == color.YCbCrModel // not Gray / CMYK
	case attachment.MimeWebP:
		scanWebP(data, &det)
		det.clean8sRGB = true
	case attachment.MimeGIF:
		det.animated = bytes.Count(data, []byte{0x21, 0xF9, 0x04}) > 1
	}
	if det.orientation >= 5 {
		det.width, det.height = det.height, det.width
	}
	return det, nil
}

// scanPNG reads IHDR depth/color type and flags metadata chunks.
func scanPNG(data []byte, det *detectedImage) {
	const sig = 8
	for off := sig; off+8 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[off:]))
		typ := string(data[off+4 : off+8])
		body := off + 8
		if n < 0 || body+n > len(data) {
			return
		}
		switch typ {
		case "IHDR":
			if n >= 10 {
				depth, colorType := data[body+8], data[body+9]
				det.clean8sRGB = depth == 8 && (colorType == 2 || colorType == 6 || colorType == 3)
			}
		case "iCCP", "eXIf", "tEXt", "zTXt", "iTXt":
			det.metadata = true
		case "acTL":
			det.animated = true
		case "IEND":
			return
		}
		off = body + n + 4
	}
}

// scanWebP reads the VP8X feature flags.
func scanWebP(data []byte, det *detectedImage) {
	if len(data) < 21 || string(data[12:16]) != "VP8X" {
		return
	}
	flags := data[20]
	det.animated = flags&0x02 != 0
	det.metadata = flags&(0x20|0x08|0x04) != 0 // ICC | EXIF | XMP
}

// scanJPEG flags APP metadata segments and reads the EXIF orientation.
func scanJPEG(data []byte, det *detectedImage) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return
	}
	for off := 2; off+4 <= len(data); {
		if data[off] != 0xFF {
			return
		}
		marker := data[off+1]
		if marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			off += 2
			continue
		}
		if marker == 0xDA || marker == 0xD9 { // start of scan / end of image
			return
		}
		n := int(binary.BigEndian.Uint16(data[off+2:]))
		seg := off + 4
		end := off + 2 + n
		if n < 2 || end > len(data) {
			return
		}
		switch marker {
		case 0xE1: // APP1: EXIF or XMP
			det.metadata = true
			if bytes.HasPrefix(data[seg:end], []byte("Exif\x00\x00")) {
				if o := exifOrientation(data[seg+6 : end]); o >= 1 && o <= 8 {
					det.orientation = o
				}
			}
		case 0xE2, 0xED: // APP2 ICC, APP13 IPTC
			det.metadata = true
		}
		off = end
	}
}

// exifOrientation reads tag 0x0112 from IFD0 of a TIFF block.
func exifOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 0
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	ifd := int(bo.Uint32(tiff[4:]))
	if ifd+2 > len(tiff) {
		return 0
	}
	count := int(bo.Uint16(tiff[ifd:]))
	for i := 0; i < count; i++ {
		e := ifd + 2 + i*12
		if e+12 > len(tiff) {
			return 0
		}
		if bo.Uint16(tiff[e:]) == 0x0112 {
			return int(bo.Uint16(tiff[e+8:]))
		}
	}
	return 0
}

// orient applies an EXIF orientation (1..8) to src.
func orient(src image.Image, o int) image.Image {
	if o <= 1 || o > 8 {
		return src
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dw, dh := sw, sh
	if o >= 5 {
		dw, dh = sh, sw
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = sw-1-x, y
			case 3:
				sx, sy = sw-1-x, sh-1-y
			case 4:
				sx, sy = x, sh-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, sh-1-x
			case 7:
				sx, sy = sw-1-y, sh-1-x
			case 8:
				sx, sy = sw-1-y, x
			}
			dst.Set(x, y, src.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst
}
