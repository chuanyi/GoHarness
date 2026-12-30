//go:build windows && (amd64 || arm64)

package windows

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/png"
	"slices"
	"strings"
	"unsafe"

	"github.com/egoist/mygo/internal/platform"
	"github.com/egoist/mygo/transfer"
)

const (
	clipboardMetadataFormat = "MyGo.Transfer.Metadata.v1"
	clipboardLazyPrefix     = "MyGo.Transfer.Length.v2:"
	clipboardLengthPrefix   = "MyGo.Transfer.Length:"
)

func clipboardLazyLengthFormat(f transfer.Format) string {
	sum := sha256.Sum256([]byte(strings.ToLower(string(f))))
	return clipboardLazyPrefix + hex.EncodeToString(sum[:])
}

func privateClipboardMetadata(f transfer.Format) bool {
	name := strings.ToLower(string(f))
	return name == strings.ToLower(clipboardMetadataFormat) ||
		strings.HasPrefix(name, strings.ToLower(clipboardLengthPrefix)) ||
		strings.HasPrefix(name, strings.ToLower(clipboardLazyPrefix))
}

func privateClipboardFormat(f transfer.Format) bool {
	return f == platform.DragSessionFormat || f == "DataObject" || f == "Ole Private Data" || privateClipboardMetadata(f)
}

// winConcealedFormat marks the clipboard's content confidential: while it is
// on the clipboard, with any data, Windows keeps every format out of the
// clipboard history and off the cloud clipboard.
const winConcealedFormat = "ExcludeClipboardContentFromMonitorProcessing"

var (
	procOleSetClipboard       = ole32.NewProc("OleSetClipboard")
	procOleFlushClipboard     = ole32.NewProc("OleFlushClipboard")
	procOleIsCurrentClipboard = ole32.NewProc("OleIsCurrentClipboard")
	winClipboard              *winClipboardSource
)

type winClipboardSource struct {
	object   uintptr
	data     transfer.Data
	released func()
}

func (s *winClipboardSource) release() {
	if winClipboard == s {
		winClipboard = nil
	}
	s.data = transfer.Data{}
	if fn := s.released; fn != nil {
		s.released = nil
		fn()
	}
}

func currentWinClipboard() *winClipboardSource {
	s := winClipboard
	if s != nil {
		hr, _, _ := procOleIsCurrentClipboard.Call(s.object)
		if hr != sOK {
			winClipboard = nil
			return nil
		}
	}
	return s
}

func (clipboard) WriteData(data transfer.Data, concealed bool, released func()) error {
	// One OLE initialization/vtable per process, shared with native drags.
	dropOnce.Do(initDropTarget)
	if len(data.Formats()) == 0 {
		hr := oleClipboard(func() uintptr { hr, _, _ := procOleSetClipboard.Call(0); return hr })
		if failed(hr) {
			return hresultError("OleSetClipboard", hr)
		}
		if released != nil {
			released()
		}
		return nil
	}
	for _, f := range data.Formats() {
		if privateClipboardFormat(f) {
			return errors.New("mygo: clipboard cannot contain native ownership metadata")
		}
	}
	object := newTransferData(data, "", true, concealed)
	defer release(object)
	if slices.Contains(dragObjects[object].formats, 0) {
		return errors.New("mygo: cannot register clipboard format")
	}
	hr := oleClipboard(func() uintptr { hr, _, _ := procOleSetClipboard.Call(object); return hr })
	if failed(hr) {
		return hresultError("OleSetClipboard", hr)
	}
	s := &winClipboardSource{object: object, data: data, released: released}
	winClipboard = s
	dragObjects[object].onRelease = s.release
	return nil
}

// clipboardFormats enumerates the open clipboard without rendering data.
// A stable OpenClipboard lock covers discovery and every selected read.
func clipboardFormats(metadata map[string]uint16) ([]transfer.Format, map[transfer.Format]uint16) {
	var offered []transfer.Format
	nativeFormats := map[transfer.Format]uint16{}
	add := func(id uint16) {
		f := oleFormat(id)
		if id == cfDIB || id == cfDIBV5 {
			f = transfer.PNG
		}
		if privateClipboardMetadata(f) {
			if metadata != nil {
				metadata[strings.ToLower(string(f))] = id
			}
			return
		}
		if f == "" || privateClipboardFormat(f) || strings.ContainsAny(string(f), "\x00\r\n") {
			return
		}
		if !slices.Contains(offered, f) {
			offered = append(offered, f)
		}
		// The registered "PNG" format, as browsers and Office copy it,
		// comes before bitmaps, whose alpha a DIB may lose, as ReadImage
		// reads it.
		if nativeFormats[f] == 0 || oleRegisteredFormatName(id) == string(f) ||
			id == uint16(cfPNG) && oleRegisteredFormatName(nativeFormats[f]) != string(f) {
			nativeFormats[f] = id
		}
		if f == transfer.FileList {
			if nativeFormats[transfer.URIList] == 0 {
				nativeFormats[transfer.URIList] = id
			}
			if !slices.Contains(offered, transfer.URIList) {
				offered = append(offered, transfer.URIList)
			}
		}
	}
	for f := uintptr(0); ; {
		f, _, _ = procEnumClipboardFormats.Call(f)
		if f == 0 {
			break
		}
		add(uint16(f))
	}
	// Windows synthesizes Unicode text and DIBs for older clipboard owners.
	for _, id := range []uint16{cfUnicodeText, cfDIB} {
		if available, _, _ := procIsClipboardFormatAvailable.Call(uintptr(id)); available != 0 {
			add(id)
		}
	}
	return offered, nativeFormats
}

func (c clipboard) Formats() []transfer.Format {
	if s := currentWinClipboard(); s != nil {
		return s.data.Formats()
	}
	if !c.open() {
		return nil
	}
	defer closeClipboard()
	formats, _ := clipboardFormats(nil)
	return formats
}

func clipboardBytes(format uint16) ([]byte, error) {
	h, _, _ := procGetClipboardData.Call(uintptr(format))
	if h == 0 {
		return nil, transfer.ErrFormat
	}
	n, _, _ := procGlobalSize.Call(h)
	if n > 64<<20 {
		return nil, errors.New("mygo: clipboard representation exceeds 64 MiB")
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return nil, errors.New("mygo: cannot lock clipboard data")
	}
	defer procGlobalUnlock.Call(h)
	return bytes.Clone(unsafe.Slice((*byte)(native(p)), n)), nil
}

func (c clipboard) ReadData(formats []transfer.Format) (transfer.Data, error) {
	requested := formats
	if s := currentWinClipboard(); s != nil {
		if len(formats) == 0 {
			formats = s.data.Formats()
		}
		d, err := s.data.Materialize(formats)
		if currentWinClipboard() != s {
			return transfer.Data{}, platform.ErrClipboardChanged
		}
		return d, err
	}
	// The lock also prevents mixing different owners while delayed data is
	// rendered. Sequence numbers cannot do this: Windows increments them
	// for ordinary delayed rendering, as well as for ownership changes.
	if !c.open() {
		return transfer.Data{}, errors.New("mygo: the clipboard is busy")
	}
	defer closeClipboard()
	metadata := make(map[string]uint16)
	offered, nativeFormats := clipboardFormats(metadata)
	if len(formats) == 0 {
		formats = offered
		if len(formats) == 0 {
			return transfer.Data{}, nil
		}
	}
	var reps []transfer.Representation
	lengths := readClipboardLengths(metadata[strings.ToLower(clipboardMetadataFormat)])
	// Reading all that is offered, a representation that can't be read,
	// as the EnterpriseDataProtectionId Notepad offers with no data, is
	// left out rather than costing the others, its text.
	all := len(requested) == 0
	for n, f := range formats {
		id := nativeFormats[f]
		if id == 0 || slices.Contains(formats[:n], f) {
			continue
		}
		b, err := readClipboardRep(f, id)
		if len(metadata) > 0 && oleRegisteredFormatName(id) == string(f) {
			// OLE can advertise a zero-length stream without a lockable
			// HGLOBAL. Its explicit length distinguishes it from missing data.
			if size, ok := clipboardPayloadLength(f, uint64(len(b)), lengths, metadata); ok {
				b, err = b[:size], nil
			}
		}
		if err != nil {
			if all {
				continue
			}
			return transfer.Data{}, err
		}
		reps = append(reps, transfer.Bytes(f, b))
	}
	if len(reps) == 0 {
		return transfer.Data{}, transfer.ErrFormat
	}
	return transfer.New(transfer.NewItem(reps...)), nil
}

func (clipboard) Flush() error {
	s := currentWinClipboard()
	if s == nil {
		return nil
	}
	// Keep the object alive while OLE relinquishes its reference.
	addRef(s.object)
	defer release(s.object)
	d, err := s.data.Materialize(s.data.Formats())
	if err != nil {
		return err
	}
	if currentWinClipboard() != s {
		return platform.ErrClipboardChanged
	}
	object := dragObjects[s.object]
	// Validate native conversions (notably PNG -> DIB) before native flush,
	// so an encoding error cannot remove the source's delayed representations.
	for _, provider := range object.providers {
		if _, err := provider(); err != nil {
			return err
		}
	}
	setTransferProviders(object, d, "")
	s.data = d
	hr := oleClipboard(func() uintptr { hr, _, _ := procOleFlushClipboard.Call(); return hr })
	if failed(hr) {
		return hresultError("OleFlushClipboard", hr)
	}
	object.onRelease = nil
	s.release()
	return nil
}

func (c clipboard) Close() {
	if currentWinClipboard() != nil {
		c.Clear()
	}
	// Remote COM references may outlive clipboard ownership. Native tracking
	// has ended; remove their Go provider closures before the app stops.
	for _, d := range dragObjects {
		if d.clipboard {
			d.providers = nil
			if fn := d.onRelease; fn != nil {
				d.onRelease = nil
				fn()
			}
		}
	}
}

// readClipboardRep reads representation f of the open clipboard, held in
// native format id, as ReadData returns it.
func readClipboardRep(f transfer.Format, id uint16) ([]byte, error) {
	var b []byte
	var err error
	if id == cfHDrop {
		h, _, _ := procGetClipboardData.Call(uintptr(id))
		if h == 0 {
			return nil, transfer.ErrFormat
		}
		files, e := transfer.FileData(droppedHDropPaths(h)...)
		if e != nil {
			return nil, e
		}
		b, err = files.Read(f)
	} else {
		b, err = clipboardBytes(id)
		if err != nil {
			return nil, err
		}
		switch id {
		case cfUnicodeText:
			b = []byte(oleText(b))
		case uint16(cfHTML):
			s := string(b)
			start, end := htmlOffset(s, "StartFragment:"), htmlOffset(s, "EndFragment:")
			if start < 0 || end < start || end > len(b) {
				return nil, errors.New("mygo: invalid CF_HTML clipboard data")
			}
			b = b[start:end]
		case cfDIB, cfDIBV5:
			img := dibToImage(b)
			if img == nil {
				return nil, errors.New("mygo: cannot convert clipboard bitmap")
			}
			var encoded bytes.Buffer
			if err = png.Encode(&encoded, img); err != nil {
				return nil, err
			}
			b = encoded.Bytes()
		default:
			if oleRegisteredFormatName(id) == "UniformResourceLocatorW" {
				b = []byte(oleText(b))
			}
		}
	}
	return b, err
}

func readClipboardLengths(id uint16) map[transfer.Format]uint64 {
	if id == 0 {
		return nil
	}
	b, err := clipboardBytes(id)
	if err != nil {
		return nil
	}
	var lengths map[transfer.Format]uint64
	if json.Unmarshal(bytes.TrimRight(b, "\x00"), &lengths) != nil {
		return nil
	}
	return lengths
}

// Metadata removes allocation padding without wrapping the registered payload.
func clipboardPayloadLength(f transfer.Format, limit uint64, lengths map[transfer.Format]uint64, metadata map[string]uint16) (uint64, bool) {
	if n, ok := lengths[f]; ok && n <= limit {
		return n, true
	}
	for _, name := range []string{clipboardLazyLengthFormat(f), clipboardLengthPrefix + string(f)} {
		id := metadata[strings.ToLower(name)]
		if id == 0 {
			continue
		}
		length, err := clipboardBytes(id)
		if err == nil && len(length) >= 8 {
			if n := binary.LittleEndian.Uint64(length); n <= limit {
				return n, true
			}
		}
	}
	return 0, false
}
