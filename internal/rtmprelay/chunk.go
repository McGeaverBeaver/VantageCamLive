package rtmprelay

import (
	"encoding/binary"
	"fmt"
)

// RTMP message types.
const (
	MsgSetChunkSize = 1
	MsgAbort        = 2
	MsgAudio        = 8
	MsgVideo        = 9
	MsgAMF3Data     = 15
	MsgAMF3Command  = 17
	MsgAMF0Data     = 18
	MsgAMF0Command  = 20
	MsgAggregate    = 22
)

// Message is one reassembled RTMP message.
type Message struct {
	CSID      uint32
	Type      byte
	StreamID  uint32
	Timestamp uint32
	Payload   []byte
}

type chanState struct {
	tsField   uint32
	timestamp uint32
	size      uint32
	typ       byte
	streamID  uint32
	buf       []byte
	inMsg     bool
	remaining uint32
}

// ChunkReader is an incremental RTMP chunk-stream parser (client to server).
// It mirrors FFmpeg's own reader (libavformat/rtmppkt.c), including the
// extended-timestamp field on type-3 chunks, which a 24/7 stream reaches
// after 4.66 hours.
type ChunkReader struct {
	ChunkSize uint32
	chans     map[uint32]*chanState
	buf       []byte
}

// NewChunkReader starts with RTMP's default 128-byte chunks.
func NewChunkReader() *ChunkReader {
	return &ChunkReader{ChunkSize: 128, chans: map[uint32]*chanState{}}
}

// Feed adds bytes and returns every message completed by them.
func (r *ChunkReader) Feed(data []byte) ([]Message, error) {
	r.buf = append(r.buf, data...)
	buf := r.buf
	n := len(buf)
	pos := 0
	var out []Message
	for pos < n {
		start := pos
		b0 := buf[pos]
		fmtType := b0 >> 6
		csid := uint32(b0 & 0x3F)
		pos++
		switch csid {
		case 0:
			if pos+1 > n {
				pos = start
				goto done
			}
			csid = 64 + uint32(buf[pos])
			pos++
		case 1:
			if pos+2 > n {
				pos = start
				goto done
			}
			csid = 64 + uint32(buf[pos]) + uint32(buf[pos+1])<<8
			pos += 2
		}
		hdrLen := [4]int{11, 7, 3, 0}[fmtType]
		if pos+hdrLen > n {
			pos = start
			goto done
		}
		st := r.chans[csid]
		if st == nil {
			if fmtType != 0 {
				return out, fmt.Errorf("chunk stream %d starts without a full header", csid)
			}
			st = &chanState{}
			r.chans[csid] = st
		}
		size, typ, sid, tsField := st.size, st.typ, st.streamID, st.tsField
		if fmtType <= 2 {
			tsField = uint32(buf[pos])<<16 | uint32(buf[pos+1])<<8 | uint32(buf[pos+2])
		}
		if fmtType <= 1 {
			size = uint32(buf[pos+3])<<16 | uint32(buf[pos+4])<<8 | uint32(buf[pos+5])
			typ = buf[pos+6]
		}
		if fmtType == 0 {
			sid = binary.LittleEndian.Uint32(buf[pos+7:])
		}
		pos += hdrLen
		tsValue := tsField
		if tsField == 0xFFFFFF {
			if pos+4 > n {
				pos = start
				goto done
			}
			tsValue = binary.BigEndian.Uint32(buf[pos:])
			pos += 4
		}
		need := size
		if st.inMsg {
			need = st.remaining
		}
		take := min(r.ChunkSize, need)
		if pos+int(take) > n {
			pos = start
			goto done
		}
		if !st.inMsg {
			if fmtType == 0 {
				st.timestamp = tsValue
			} else {
				st.timestamp += tsValue
			}
			st.tsField, st.size, st.typ, st.streamID = tsField, size, typ, sid
			st.buf = make([]byte, 0, size)
			st.inMsg = true
			st.remaining = size
		} else if fmtType != 3 {
			// FFmpeg never sends this; tolerate a header refresh mid-message
			st.tsField = tsField
		}
		st.buf = append(st.buf, buf[pos:pos+int(take)]...)
		st.remaining -= take
		pos += int(take)
		if st.remaining == 0 {
			msg := Message{csid, st.typ, st.streamID, st.timestamp, st.buf}
			st.buf, st.inMsg = nil, false
			out = append(out, msg)
			if msg.Type == MsgSetChunkSize && len(msg.Payload) >= 4 {
				r.ChunkSize = max(1, binary.BigEndian.Uint32(msg.Payload)&0x7FFFFFFF)
			} else if msg.Type == MsgAbort && len(msg.Payload) >= 4 {
				if a := r.chans[binary.BigEndian.Uint32(msg.Payload)]; a != nil {
					a.buf, a.inMsg, a.remaining = nil, false, 0
				}
			}
		}
	}
done:
	r.buf = append(r.buf[:0], buf[pos:]...)
	return out, nil
}

func basicHeader(out []byte, fmtType byte, csid uint32) []byte {
	switch {
	case csid < 64:
		return append(out, fmtType<<6|byte(csid))
	case csid < 320:
		return append(out, fmtType<<6, byte(csid-64))
	}
	c := csid - 64
	return append(out, fmtType<<6|1, byte(c), byte(c>>8))
}

// EncodeMessage serialises a message with a type-0 header and type-3
// continuation chunks.
func EncodeMessage(m Message, chunkSize uint32) []byte {
	ts := m.Timestamp
	ext := ts >= 0xFFFFFF
	field := ts
	if ext {
		field = 0xFFFFFF
	}
	size := uint32(len(m.Payload))
	out := basicHeader(nil, 0, m.CSID)
	out = append(out, byte(field>>16), byte(field>>8), byte(field),
		byte(size>>16), byte(size>>8), byte(size), m.Type)
	out = binary.LittleEndian.AppendUint32(out, m.StreamID)
	var extBytes []byte
	if ext {
		extBytes = binary.BigEndian.AppendUint32(nil, ts)
	}
	out = append(out, extBytes...)
	cont := append(basicHeader(nil, 3, m.CSID), extBytes...)
	if chunkSize == 0 {
		chunkSize = 128
	}
	for off := uint32(0); ; {
		end := min(off+chunkSize, size)
		out = append(out, m.Payload[off:end]...)
		off = end
		if off >= size {
			break
		}
		out = append(out, cont...)
	}
	return out
}
