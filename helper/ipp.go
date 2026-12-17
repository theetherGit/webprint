package main

// Reading and writing IPP messages: what a print dialog says to a printer and
// what the printer answers. Only the parts a driverless printer needs.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
)

const (
	// groups
	tagOperation   = 0x01
	tagJob         = 0x02
	tagEnd         = 0x03
	tagPrinter     = 0x04
	tagUnsupported = 0x05

	// values
	tagNoValue    = 0x13
	tagInteger    = 0x21
	tagBoolean    = 0x22
	tagEnum       = 0x23
	tagResolution = 0x32
	tagRange      = 0x33
	tagBegCol     = 0x34
	tagTextLang   = 0x35
	tagNameLang   = 0x36
	tagEndCol     = 0x37
	tagText       = 0x41
	tagName       = 0x42
	tagKeyword    = 0x44
	tagURI        = 0x45
	tagCharset    = 0x47
	tagLanguage   = 0x48
	tagMime       = 0x49
	tagMember     = 0x4a

	// operations
	opPrintJob      = 0x0002
	opValidateJob   = 0x0004
	opCreateJob     = 0x0005
	opSendDocument  = 0x0006
	opCancelJob     = 0x0008
	opGetJobAttrs   = 0x0009
	opGetJobs       = 0x000a
	opGetPrinter    = 0x000b
	opCancelMyJobs  = 0x0039
	opCloseJob      = 0x003b
	opIdentify      = 0x003c
	stOK            = 0x0000
	stBadRequest    = 0x0400
	stNotPossible   = 0x0404
	stNotFound      = 0x0406
	stDocFormat     = 0x040a
	stInternal      = 0x0500
	stOpUnsupported = 0x0501

	// job-state
	jobPending    = 3
	jobHeld       = 4
	jobProcessing = 5
	jobCanceled   = 7
	jobAborted    = 8
	jobCompleted  = 9
)

type (
	ippRange struct{ lo, hi int }
	ippRes   struct{ x, y int } // dots per inch
	ippAttr  struct {
		name string
		tag  byte
		vals []any // int, bool, string, ippRange, ippRes, ippCol, []byte or nil
	}
	ippCol   []ippAttr // a collection: an attribute whose value is more attributes
	ippGroup struct {
		tag   byte
		attrs []ippAttr
	}
	ippMsg struct {
		major, minor byte
		code         uint16 // the operation in a request, the status in a response
		id           uint32
		groups       []ippGroup
	}
)

// get returns the first attribute with this name, in any group.
func (m *ippMsg) get(name string) *ippAttr {
	for gi := range m.groups {
		for ai := range m.groups[gi].attrs {
			if m.groups[gi].attrs[ai].name == name {
				return &m.groups[gi].attrs[ai]
			}
		}
	}
	return nil
}

func (m *ippMsg) str(name string) string {
	if a := m.get(name); a != nil && len(a.vals) > 0 {
		if s, ok := a.vals[0].(string); ok {
			return s
		}
	}
	return ""
}

func (m *ippMsg) num(name string, def int) int {
	if a := m.get(name); a != nil && len(a.vals) > 0 {
		if n, ok := a.vals[0].(int); ok {
			return n
		}
	}
	return def
}

func (m *ippMsg) strs(name string) []string {
	var out []string
	if a := m.get(name); a != nil {
		for _, v := range a.vals {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func (c ippCol) member(name string) *ippAttr {
	for i := range c {
		if c[i].name == name {
			return &c[i]
		}
	}
	return nil
}

var errIPP = errors.New("not a valid IPP message")

// readIPP reads a message's header and attributes and stops after the
// end-of-attributes tag, so that a document that follows is still unread in r.
// limit caps the bytes of attributes accepted.
func readIPP(r *bufio.Reader, limit int) (*ippMsg, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, errIPP
	}
	m := &ippMsg{major: hdr[0], minor: hdr[1], code: binary.BigEndian.Uint16(hdr[2:4]), id: binary.BigEndian.Uint32(hdr[4:8])}
	for {
		tag, err := r.ReadByte()
		if err != nil {
			return nil, errIPP
		}
		if tag == tagEnd {
			return m, nil
		}
		if tag <= 0x0f {
			if limit -= 32; limit < 0 { // about what a group takes up here
				return nil, errors.New("IPP request too large")
			}
			m.groups = append(m.groups, ippGroup{tag: tag})
			continue
		}
		name, val, err := readNameValue(r, &limit)
		if err != nil || len(m.groups) == 0 {
			return nil, errIPP
		}
		var v any
		if tag == tagBegCol {
			if v, err = readCol(r, &limit, 0); err != nil {
				return nil, err
			}
		} else {
			v = decodeValue(tag, val)
		}
		g := &m.groups[len(m.groups)-1]
		if name == "" { // one more value of the attribute before
			if len(g.attrs) == 0 {
				return nil, errIPP
			}
			last := &g.attrs[len(g.attrs)-1]
			last.vals = append(last.vals, v)
		} else {
			g.attrs = append(g.attrs, ippAttr{name: name, tag: tag, vals: []any{v}})
		}
	}
}

func readNameValue(r *bufio.Reader, limit *int) (string, []byte, error) {
	var parts [2][]byte
	for i := range parts {
		var n [2]byte
		if _, err := io.ReadFull(r, n[:]); err != nil {
			return "", nil, errIPP
		}
		size := int(binary.BigEndian.Uint16(n[:]))
		if *limit -= size + 3; *limit < 0 {
			return "", nil, errors.New("IPP request too large")
		}
		parts[i] = make([]byte, size)
		if _, err := io.ReadFull(r, parts[i]); err != nil {
			return "", nil, errIPP
		}
	}
	return string(parts[0]), parts[1], nil
}

// readCol reads the members of a collection up to its end tag.
func readCol(r *bufio.Reader, limit *int, depth int) (ippCol, error) {
	if depth > 8 {
		return nil, errIPP
	}
	var col ippCol
	for {
		tag, err := r.ReadByte()
		if err != nil {
			return nil, errIPP
		}
		_, val, err := readNameValue(r, limit)
		if err != nil {
			return nil, err
		}
		switch {
		case tag == tagEndCol:
			return col, nil
		case tag == tagMember:
			col = append(col, ippAttr{name: string(val)})
		case len(col) == 0:
			return nil, errIPP
		default:
			m := &col[len(col)-1]
			var v any
			if tag == tagBegCol {
				if v, err = readCol(r, limit, depth+1); err != nil {
					return nil, err
				}
			} else {
				v = decodeValue(tag, val)
			}
			m.tag, m.vals = tag, append(m.vals, v)
		}
	}
}

func decodeValue(tag byte, val []byte) any {
	switch {
	case tag == tagInteger || tag == tagEnum:
		if len(val) == 4 {
			return int(int32(binary.BigEndian.Uint32(val)))
		}
	case tag == tagBoolean:
		if len(val) == 1 {
			return val[0] != 0
		}
	case tag == tagRange:
		if len(val) == 8 {
			return ippRange{int(int32(binary.BigEndian.Uint32(val))), int(int32(binary.BigEndian.Uint32(val[4:])))}
		}
	case tag == tagResolution:
		if len(val) == 9 {
			return ippRes{int(int32(binary.BigEndian.Uint32(val))), int(int32(binary.BigEndian.Uint32(val[4:])))}
		}
	case tag == tagTextLang || tag == tagNameLang: // language, then the text
		if len(val) >= 2 {
			skip := 2 + int(binary.BigEndian.Uint16(val))
			if len(val) >= skip+2 {
				n := int(binary.BigEndian.Uint16(val[skip:]))
				if len(val) >= skip+2+n {
					return string(val[skip+2 : skip+2+n])
				}
			}
		}
	case tag >= 0x40:
		return string(val)
	case tag < 0x20: // out-of-band: no-value, unknown...
		return nil
	}
	return val
}

// ippWriter builds a response.
type ippWriter struct{ b bytes.Buffer }

// newResponse starts the answer to req: header, then the operation group
// every answer begins with.
func newResponse(req *ippMsg, status uint16, message string) *ippWriter {
	w := &ippWriter{}
	major, minor := byte(2), byte(0)
	if req.major == 1 {
		major, minor = 1, 1
	}
	w.b.Write([]byte{major, minor})
	binary.Write(&w.b, binary.BigEndian, status)
	binary.Write(&w.b, binary.BigEndian, req.id)
	w.group(tagOperation)
	w.add(tagCharset, "attributes-charset", "utf-8")
	w.add(tagLanguage, "attributes-natural-language", "en")
	if message != "" {
		w.add(tagText, "status-message", message)
	}
	return w
}

func (w *ippWriter) group(tag byte) { w.b.WriteByte(tag) }

func (w *ippWriter) tlv(tag byte, name string, val []byte) {
	w.b.WriteByte(tag)
	binary.Write(&w.b, binary.BigEndian, uint16(len(name)))
	w.b.WriteString(name)
	binary.Write(&w.b, binary.BigEndian, uint16(len(val)))
	w.b.Write(val)
}

// add writes one attribute with one or more values. For a collection the tag
// is ignored.
func (w *ippWriter) add(tag byte, name string, vals ...any) {
	for i, v := range vals {
		n := name
		if i > 0 {
			n = ""
		}
		if col, ok := v.(ippCol); ok {
			w.col(n, col)
		} else {
			w.tlv(tag, n, encodeValue(v))
		}
	}
}

func (w *ippWriter) col(name string, c ippCol) {
	w.tlv(tagBegCol, name, nil)
	for _, m := range c {
		w.tlv(tagMember, "", []byte(m.name))
		for _, v := range m.vals {
			if sub, ok := v.(ippCol); ok {
				w.col("", sub)
			} else {
				w.tlv(m.tag, "", encodeValue(v))
			}
		}
	}
	w.tlv(tagEndCol, "", nil)
}

func encodeValue(v any) []byte {
	be := binary.BigEndian
	switch x := v.(type) {
	case int:
		return be.AppendUint32(nil, uint32(int32(x)))
	case bool:
		if x {
			return []byte{1}
		}
		return []byte{0}
	case string:
		if len(x) > 1023 {
			x = x[:1023]
		}
		return []byte(x)
	case ippRange:
		return be.AppendUint32(be.AppendUint32(nil, uint32(int32(x.lo))), uint32(int32(x.hi)))
	case ippRes:
		return append(be.AppendUint32(be.AppendUint32(nil, uint32(x.x)), uint32(x.y)), 3) // 3 = per inch
	case []byte:
		return x
	}
	return nil
}

func (w *ippWriter) bytes() []byte {
	w.b.WriteByte(tagEnd)
	return w.b.Bytes()
}

// anys lets a []string or []int be passed as the values of one attribute.
func anys[T any](list []T) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}
