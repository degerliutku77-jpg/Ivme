// Package gguf reads the metadata header of GGUF model files.
package gguf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Info is the subset of metadata Ivme needs for memory planning.
type Info struct {
	Version         uint32 `json:"version"`
	Arch            string `json:"arch"`
	Name            string `json:"name,omitempty"`
	SizeLabel       string `json:"sizeLabel,omitempty"`
	Type            string `json:"type,omitempty"` // "model" or "mmproj"
	FileType        int    `json:"fileType"`
	Layers          int    `json:"layers"`
	ContextLength   int    `json:"contextLength"`
	Embedding       int    `json:"embedding"`
	HeadCount       int    `json:"headCount"`
	HeadCountKV     int    `json:"headCountKv"`
	KeyLength       int    `json:"keyLength"`
	ValueLength     int    `json:"valueLength"`
	Experts         int    `json:"experts"`
	ExpertsUsed     int    `json:"expertsUsed"`
	SplitCount      int    `json:"splitCount"`
	HasChatTemplate bool   `json:"hasChatTemplate"`
	TensorCount     uint64 `json:"tensorCount"`
	// ThinkSwitch: the chat template can turn the model's thinking off.
	ThinkSwitch bool `json:"thinkSwitch,omitempty"`
	// ExpertShare is the part of the weights in mixture-of-experts tensors
	// (only a few of them work for each token), ExpertLayers the number of
	// layers that have them. Zero when unknown or not an MoE model.
	ExpertShare  float64 `json:"expertShare,omitempty"`
	ExpertLayers int     `json:"expertLayers,omitempty"`
}

// IsMoE reports whether the model routes tokens through experts.
func (i Info) IsMoE() bool { return i.Experts > 1 }

// KVBytesPerToken estimates the f16 KV cache cost of one token of context.
func (i Info) KVBytesPerToken() uint64 {
	if i.Layers == 0 {
		return 0
	}
	kv := i.HeadCountKV
	if kv == 0 {
		kv = i.HeadCount
	}
	kl, vl := i.KeyLength, i.ValueLength
	if kl == 0 && i.HeadCount > 0 {
		kl = i.Embedding / i.HeadCount
	}
	if vl == 0 {
		vl = kl
	}
	if kv == 0 || kl == 0 {
		// Unknown layout: assume a typical grouped-query model.
		return uint64(i.Layers) * 2 * 8 * 128 * 2
	}
	return uint64(i.Layers) * uint64(kv) * uint64(kl+vl) * 2
}

const (
	tUint8 = iota
	tInt8
	tUint16
	tInt16
	tUint32
	tInt32
	tFloat32
	tBool
	tString
	tArray
	tUint64
	tInt64
	tFloat64
)

var magic = [4]byte{'G', 'G', 'U', 'F'}

// ErrNotGGUF is returned for files without the GGUF magic.
var ErrNotGGUF = errors.New("not a GGUF file")

// ReadFile parses the header of the GGUF file at path.
func ReadFile(path string) (Info, error) {
	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	return Read(f)
}

// IsGGUF checks the magic bytes only.
func IsGGUF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var m [4]byte
	if _, err := io.ReadFull(f, m[:]); err != nil {
		return false
	}
	return m == magic
}

type reader struct {
	r *bufio.Reader
}

// Read parses a GGUF header from r.
func Read(src io.Reader) (Info, error) {
	rd := reader{r: bufio.NewReaderSize(src, 1<<16)}
	info, err := rd.info()
	if err != nil {
		return info, err
	}
	// The tensor list says how much of the model is experts. A short or
	// odd list only loses that figure.
	if info.Experts > 1 {
		if ts, err := rd.tensors(info.TensorCount); err == nil {
			if w := weigh(ts); w.Experts > 0 {
				info.ExpertShare, info.ExpertLayers = float64(w.Experts)/float64(w.Total), w.ExpertLayers
			}
		}
	}
	return info, nil
}

// info reads everything before the tensor list.
func (rd reader) info() (Info, error) {
	var m [4]byte
	if _, err := io.ReadFull(rd.r, m[:]); err != nil {
		return Info{}, err
	}
	if m != magic {
		return Info{}, ErrNotGGUF
	}
	var info Info
	var err error
	if info.Version, err = rd.u32(); err != nil {
		return info, err
	}
	if info.Version < 2 || info.Version > 3 {
		return info, fmt.Errorf("unsupported GGUF version %d", info.Version)
	}
	if info.TensorCount, err = rd.u64(); err != nil {
		return info, err
	}
	kvCount, err := rd.u64()
	if err != nil {
		return info, err
	}
	if kvCount > 1<<20 {
		return info, errors.New("corrupt GGUF header")
	}
	raw := map[string]any{}
	for i := uint64(0); i < kvCount; i++ {
		key, err := rd.str(1 << 16)
		if err != nil {
			return info, err
		}
		typ, err := rd.u32()
		if err != nil {
			return info, err
		}
		keep := wanted(key)
		v, err := rd.value(typ, keep)
		if err != nil {
			return info, fmt.Errorf("reading %q: %w", key, err)
		}
		if keep {
			raw[key] = v
		}
	}
	info.Arch, _ = raw["general.architecture"].(string)
	info.Name, _ = raw["general.name"].(string)
	info.SizeLabel, _ = raw["general.size_label"].(string)
	info.Type, _ = raw["general.type"].(string)
	info.FileType = toInt(raw["general.file_type"])
	info.SplitCount = toInt(raw["split.count"])
	tmpl, ok := raw["tokenizer.chat_template"].(string)
	info.HasChatTemplate = ok
	info.ThinkSwitch = strings.Contains(tmpl, "enable_thinking")
	a := info.Arch
	info.Layers = toInt(raw[a+".block_count"])
	info.ContextLength = toInt(raw[a+".context_length"])
	info.Embedding = toInt(raw[a+".embedding_length"])
	info.HeadCount = toInt(raw[a+".attention.head_count"])
	info.HeadCountKV = toInt(raw[a+".attention.head_count_kv"])
	info.KeyLength = toInt(raw[a+".attention.key_length"])
	info.ValueLength = toInt(raw[a+".attention.value_length"])
	info.Experts = toInt(raw[a+".expert_count"])
	info.ExpertsUsed = toInt(raw[a+".expert_used_count"])
	if a == "clip" || strings.HasSuffix(info.Type, "mmproj") {
		info.Type = "mmproj"
	}
	return info, nil
}

// Weights is what the tensors of a model take, over all its files.
type Weights struct {
	Total   uint64 // all tensors
	Experts uint64 // mixture-of-experts tensors
	// Table is the per-layer embedding table: only looked up, never
	// computed with, so the engine keeps it off the graphics card.
	Table        uint64
	ExpertLayers int // layers with experts
	KVLayers     int // layers with an attention cache; the rest are recurrent
}

// Measure adds up the tensors of a model from the headers of its files. One
// file of a split model says nothing about the layers in the others.
func Measure(paths []string) (Weights, error) {
	var all []tensor
	for _, p := range paths {
		ts, err := fileTensors(p)
		if err != nil {
			return Weights{}, err
		}
		all = append(all, ts...)
	}
	return weigh(all), nil
}

func fileTensors(path string) ([]tensor, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	rd := reader{r: bufio.NewReaderSize(f, 1<<16)}
	info, err := rd.info()
	if err != nil {
		return nil, err
	}
	ts, err := rd.tensors(info.TensorCount)
	if err != nil {
		return nil, err
	}
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	// The last tensor ends with the file.
	if n := len(ts); n > 0 {
		if data := uint64(fi.Size() - pos + int64(rd.r.Buffered())); data > ts[n-1].off {
			ts[n-1].size = data - ts[n-1].off
		}
	}
	return ts, nil
}

type tensor struct {
	name string
	blk  int // layer, or -1
	off  uint64
	size uint64
}

func weigh(ts []tensor) Weights {
	var w Weights
	experts, recurrent, attention, layers := map[int]bool{}, map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, t := range ts {
		w.Total += t.size
		if strings.HasPrefix(t.name, "per_layer_token_embd") {
			w.Table += t.size
		}
		if t.blk < 0 {
			continue
		}
		layers[t.blk] = true
		switch {
		case strings.Contains(t.name, "_exps"):
			w.Experts += t.size
			experts[t.blk] = true
		case strings.Contains(t.name, ".ssm_"):
			recurrent[t.blk] = true
		case strings.Contains(t.name, ".attn_k.") || strings.Contains(t.name, ".attn_qkv.") || strings.Contains(t.name, ".attn_kv_a"):
			attention[t.blk] = true
		}
	}
	for b := range layers {
		if attention[b] || !recurrent[b] {
			w.KVLayers++
		}
	}
	w.ExpertLayers = len(experts)
	return w
}

// tensors reads the tensor list, in file order. Sizes are the distances
// between data offsets, so the last one stays unknown.
func (rd reader) tensors(n uint64) ([]tensor, error) {
	if n > 1<<20 {
		return nil, errors.New("corrupt GGUF header")
	}
	ts := make([]tensor, 0, n)
	for i := uint64(0); i < n; i++ {
		name, err := rd.str(1 << 12)
		if err != nil {
			return nil, err
		}
		nd, err := rd.u32()
		if err != nil {
			return nil, err
		}
		if nd > 8 {
			return nil, errors.New("corrupt GGUF tensor")
		}
		for j := uint32(0); j < nd; j++ {
			if _, err := rd.u64(); err != nil {
				return nil, err
			}
		}
		if _, err := rd.u32(); err != nil { // type
			return nil, err
		}
		off, err := rd.u64()
		if err != nil {
			return nil, err
		}
		t := tensor{name: name, off: off, blk: -1}
		if rest, ok := strings.CutPrefix(name, "blk."); ok {
			if k := strings.IndexByte(rest, '.'); k > 0 {
				if v, err := strconv.Atoi(rest[:k]); err == nil {
					t.blk = v
				}
			}
		}
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].off < ts[j].off })
	for i := 0; i+1 < len(ts); i++ {
		ts[i].size = ts[i+1].off - ts[i].off
	}
	return ts, nil
}

func wanted(key string) bool {
	if strings.HasPrefix(key, "general.") || strings.HasPrefix(key, "split.") || key == "tokenizer.chat_template" {
		return true
	}
	for _, s := range []string{".block_count", ".context_length", ".embedding_length", ".attention.head_count", ".attention.head_count_kv", ".attention.key_length", ".attention.value_length", ".expert_count", ".expert_used_count"} {
		if strings.HasSuffix(key, s) {
			return true
		}
	}
	return false
}

func (rd reader) u32() (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(rd.r, b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b[:]), nil
}

func (rd reader) u64() (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(rd.r, b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func (rd reader) str(limit uint64) (string, error) {
	n, err := rd.u64()
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", errors.New("string too long")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(rd.r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func (rd reader) skipStr() error {
	n, err := rd.u64()
	if err != nil {
		return err
	}
	if n > 1<<32 {
		return errors.New("string too long")
	}
	_, err = rd.r.Discard(int(n))
	return err
}

func scalarSize(t uint32) int {
	switch t {
	case tUint8, tInt8, tBool:
		return 1
	case tUint16, tInt16:
		return 2
	case tUint32, tInt32, tFloat32:
		return 4
	case tUint64, tInt64, tFloat64:
		return 8
	}
	return 0
}

func (rd reader) value(t uint32, keep bool) (any, error) {
	switch t {
	case tString:
		if !keep {
			return nil, rd.skipStr()
		}
		return rd.str(1 << 26)
	case tArray:
		et, err := rd.u32()
		if err != nil {
			return nil, err
		}
		n, err := rd.u64()
		if err != nil {
			return nil, err
		}
		if et == tString {
			for i := uint64(0); i < n; i++ {
				if err := rd.skipStr(); err != nil {
					return nil, err
				}
			}
			return nil, nil
		}
		sz := scalarSize(et)
		if sz == 0 {
			// Nested arrays are not used by real models; walk them anyway.
			for i := uint64(0); i < n; i++ {
				if _, err := rd.value(et, false); err != nil {
					return nil, err
				}
			}
			return nil, nil
		}
		if keep && n <= 4096 {
			// Per-layer values (e.g. head_count_kv on some models): keep the max.
			var best float64
			for i := uint64(0); i < n; i++ {
				v, err := rd.value(et, true)
				if err != nil {
					return nil, err
				}
				if f := toFloat(v); f > best {
					best = f
				}
			}
			return best, nil
		}
		total := uint64(sz) * n
		for total > 0 {
			step := total
			if step > 1<<30 {
				step = 1 << 30
			}
			if _, err := rd.r.Discard(int(step)); err != nil {
				return nil, err
			}
			total -= step
		}
		return nil, nil
	}
	sz := scalarSize(t)
	if sz == 0 {
		return nil, fmt.Errorf("unknown value type %d", t)
	}
	var b [8]byte
	if _, err := io.ReadFull(rd.r, b[:sz]); err != nil {
		return nil, err
	}
	switch t {
	case tUint8:
		return uint64(b[0]), nil
	case tInt8:
		return int64(int8(b[0])), nil
	case tBool:
		return b[0] != 0, nil
	case tUint16:
		return uint64(binary.LittleEndian.Uint16(b[:])), nil
	case tInt16:
		return int64(int16(binary.LittleEndian.Uint16(b[:]))), nil
	case tUint32:
		return uint64(binary.LittleEndian.Uint32(b[:])), nil
	case tInt32:
		return int64(int32(binary.LittleEndian.Uint32(b[:]))), nil
	case tFloat32:
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(b[:]))), nil
	case tUint64:
		return binary.LittleEndian.Uint64(b[:]), nil
	case tInt64:
		return int64(binary.LittleEndian.Uint64(b[:])), nil
	case tFloat64:
		return math.Float64frombits(binary.LittleEndian.Uint64(b[:])), nil
	}
	return nil, nil
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case uint64:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

func toInt(v any) int {
	return int(toFloat(v))
}
