package gguf

import (
	"bytes"
	"encoding/binary"
)

// Builder writes minimal GGUF headers. It is used by tests and by the
// development tools that create placeholder models.
type Builder struct {
	buf bytes.Buffer
	n   uint64
	kv  bytes.Buffer
}

func (b *Builder) key(k string, t uint32) {
	binary.Write(&b.kv, binary.LittleEndian, uint64(len(k)))
	b.kv.WriteString(k)
	binary.Write(&b.kv, binary.LittleEndian, t)
	b.n++
}

func (b *Builder) Str(k, v string) *Builder {
	b.key(k, tString)
	binary.Write(&b.kv, binary.LittleEndian, uint64(len(v)))
	b.kv.WriteString(v)
	return b
}

func (b *Builder) U32(k string, v uint32) *Builder {
	b.key(k, tUint32)
	binary.Write(&b.kv, binary.LittleEndian, v)
	return b
}

func (b *Builder) StrArray(k string, items ...string) *Builder {
	b.key(k, tArray)
	binary.Write(&b.kv, binary.LittleEndian, uint32(tString))
	binary.Write(&b.kv, binary.LittleEndian, uint64(len(items)))
	for _, s := range items {
		binary.Write(&b.kv, binary.LittleEndian, uint64(len(s)))
		b.kv.WriteString(s)
	}
	return b
}

func (b *Builder) I32Array(k string, items ...int32) *Builder {
	b.key(k, tArray)
	binary.Write(&b.kv, binary.LittleEndian, uint32(tInt32))
	binary.Write(&b.kv, binary.LittleEndian, uint64(len(items)))
	for _, v := range items {
		binary.Write(&b.kv, binary.LittleEndian, v)
	}
	return b
}

func (b *Builder) Bytes() []byte {
	var out bytes.Buffer
	out.WriteString("GGUF")
	binary.Write(&out, binary.LittleEndian, uint32(3))
	binary.Write(&out, binary.LittleEndian, uint64(0))
	binary.Write(&out, binary.LittleEndian, b.n)
	out.Write(b.kv.Bytes())
	return out.Bytes()
}
