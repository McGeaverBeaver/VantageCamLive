package rtmprelay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// AMF0 values decode to: float64, bool, string, nil, Undefined, Object,
// EcmaArray and []any. Objects keep their key order.

// Undefined is the AMF0 undefined marker.
type Undefined struct{}

// Prop is one key/value pair of an AMF0 object.
type Prop struct {
	Key string
	Val any
}

// Object is an AMF0 anonymous object, in wire order.
type Object []Prop

// EcmaArray is an AMF0 ECMA array (an object with a count prefix).
type EcmaArray []Prop

// Get returns the value for key.
func (o Object) Get(key string) (any, bool) {
	for _, p := range o {
		if p.Key == key {
			return p.Val, true
		}
	}
	return nil, false
}

// Set replaces key's value, or appends it.
func (o *Object) Set(key string, v any) {
	for i := range *o {
		if (*o)[i].Key == key {
			(*o)[i].Val = v
			return
		}
	}
	*o = append(*o, Prop{key, v})
}

// Delete removes key.
func (o *Object) Delete(key string) {
	out := (*o)[:0]
	for _, p := range *o {
		if p.Key != key {
			out = append(out, p)
		}
	}
	*o = out
}

// ErrAMFUnsupported is returned for truncated or unknown AMF0 data.
var ErrAMFUnsupported = errors.New("unsupported AMF0")

func amfErr(msg string) error { return fmt.Errorf("%w: %s", ErrAMFUnsupported, msg) }

// DecodeAMF0 decodes every AMF0 value in buf.
func DecodeAMF0(buf []byte) ([]any, error) {
	d := amfDecoder{buf: buf}
	var out []any
	for d.pos < len(buf) {
		v, err := d.value(0)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

type amfDecoder struct {
	buf []byte
	pos int
}

func (d *amfDecoder) need(n int) error {
	if d.pos+n > len(d.buf) {
		return amfErr("truncated")
	}
	return nil
}

func (d *amfDecoder) str(long bool) (string, error) {
	var ln int
	if long {
		if err := d.need(4); err != nil {
			return "", err
		}
		ln = int(binary.BigEndian.Uint32(d.buf[d.pos:]))
		d.pos += 4
	} else {
		if err := d.need(2); err != nil {
			return "", err
		}
		ln = int(binary.BigEndian.Uint16(d.buf[d.pos:]))
		d.pos += 2
	}
	if ln < 0 || d.need(ln) != nil {
		return "", amfErr("truncated")
	}
	s := string(d.buf[d.pos : d.pos+ln])
	d.pos += ln
	return s, nil
}

func (d *amfDecoder) props() ([]Prop, error) {
	props := []Prop{}
	for {
		key, err := d.str(false)
		if err != nil {
			return nil, err
		}
		if key == "" && d.pos < len(d.buf) && d.buf[d.pos] == 0x09 {
			d.pos++
			return props, nil
		}
		v, err := d.value(1)
		if err != nil {
			return nil, err
		}
		props = append(props, Prop{key, v})
	}
}

func (d *amfDecoder) value(depth int) (any, error) {
	if depth > 32 {
		return nil, amfErr("nested too deep")
	}
	if err := d.need(1); err != nil {
		return nil, err
	}
	t := d.buf[d.pos]
	d.pos++
	switch t {
	case 0x00:
		if err := d.need(8); err != nil {
			return nil, err
		}
		v := math.Float64frombits(binary.BigEndian.Uint64(d.buf[d.pos:]))
		d.pos += 8
		return v, nil
	case 0x01:
		if err := d.need(1); err != nil {
			return nil, err
		}
		v := d.buf[d.pos] != 0
		d.pos++
		return v, nil
	case 0x02:
		return d.str(false)
	case 0x0C:
		return d.str(true)
	case 0x03:
		p, err := d.props()
		return Object(p), err
	case 0x08:
		if err := d.need(4); err != nil {
			return nil, err
		}
		d.pos += 4 // approximate count, recomputed on encode
		p, err := d.props()
		return EcmaArray(p), err
	case 0x05:
		return nil, nil
	case 0x06:
		return Undefined{}, nil
	case 0x0A:
		if err := d.need(4); err != nil {
			return nil, err
		}
		cnt := int(binary.BigEndian.Uint32(d.buf[d.pos:]))
		d.pos += 4
		if cnt > len(d.buf) {
			return nil, amfErr("truncated")
		}
		arr := make([]any, 0, cnt)
		for i := 0; i < cnt; i++ {
			v, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	}
	return nil, amfErr(fmt.Sprintf("type 0x%02x", t))
}

// EncodeAMF0 encodes values in order.
func EncodeAMF0(values ...any) ([]byte, error) {
	var out []byte
	for _, v := range values {
		var err error
		if out, err = encodeValue(out, v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func encodeKey(out []byte, k string) []byte {
	out = binary.BigEndian.AppendUint16(out, uint16(len(k)))
	return append(out, k...)
}

func encodeProps(out []byte, props []Prop) ([]byte, error) {
	var err error
	for _, p := range props {
		out = encodeKey(out, p.Key)
		if out, err = encodeValue(out, p.Val); err != nil {
			return nil, err
		}
	}
	return append(out, 0, 0, 0x09), nil
}

func encodeValue(out []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(out, 0x05), nil
	case Undefined:
		return append(out, 0x06), nil
	case bool:
		b := byte(0)
		if t {
			b = 1
		}
		return append(out, 0x01, b), nil
	case float64:
		out = append(out, 0x00)
		return binary.BigEndian.AppendUint64(out, math.Float64bits(t)), nil
	case int:
		return encodeValue(out, float64(t))
	case string:
		if len(t) > 0xFFFF {
			out = append(out, 0x0C)
			out = binary.BigEndian.AppendUint32(out, uint32(len(t)))
		} else {
			out = append(out, 0x02)
			out = binary.BigEndian.AppendUint16(out, uint16(len(t)))
		}
		return append(out, t...), nil
	case Object:
		return encodeProps(append(out, 0x03), t)
	case EcmaArray:
		out = append(out, 0x08)
		out = binary.BigEndian.AppendUint32(out, uint32(len(t)))
		return encodeProps(out, t)
	case []any:
		out = append(out, 0x0A)
		out = binary.BigEndian.AppendUint32(out, uint32(len(t)))
		var err error
		for _, x := range t {
			if out, err = encodeValue(out, x); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, amfErr(fmt.Sprintf("%T", v))
}
