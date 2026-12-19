package gguf

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestReadMoE(t *testing.T) {
	b := (&Builder{}).
		Str("general.architecture", "qwen3moe").
		Str("general.name", "Test MoE").
		U32("general.file_type", 15).
		U32("qwen3moe.block_count", 48).
		U32("qwen3moe.context_length", 262144).
		U32("qwen3moe.embedding_length", 2048).
		U32("qwen3moe.attention.head_count", 32).
		U32("qwen3moe.attention.head_count_kv", 4).
		U32("qwen3moe.attention.key_length", 128).
		U32("qwen3moe.expert_count", 128).
		U32("qwen3moe.expert_used_count", 8).
		StrArray("tokenizer.ggml.tokens", "a", "b", "c").
		Str("tokenizer.chat_template", "{{ messages }}")
	info, err := Read(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if info.Arch != "qwen3moe" || info.Layers != 48 || info.Experts != 128 || !info.IsMoE() {
		t.Fatalf("unexpected info: %+v", info)
	}
	if !info.HasChatTemplate || info.FileType != 15 || info.ContextLength != 262144 {
		t.Fatalf("unexpected info: %+v", info)
	}
	// 48 layers * 4 kv heads * (128+128) * 2 bytes
	if got, want := info.KVBytesPerToken(), uint64(48*4*256*2); got != want {
		t.Fatalf("kv bytes = %d, want %d", got, want)
	}
}

func TestPerLayerHeadCount(t *testing.T) {
	b := (&Builder{}).
		Str("general.architecture", "gemma4").
		U32("gemma4.block_count", 30).
		U32("gemma4.embedding_length", 2560).
		U32("gemma4.attention.head_count", 8).
		I32Array("gemma4.attention.head_count_kv", 2, 2, 4, 2)
	info, err := Read(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if info.HeadCountKV != 4 {
		t.Fatalf("head_count_kv = %d, want 4", info.HeadCountKV)
	}
}

func TestNotGGUF(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.bin")
	os.WriteFile(p, []byte("hello world"), 0o644)
	if IsGGUF(p) {
		t.Fatal("expected false")
	}
	if _, err := ReadFile(p); err != ErrNotGGUF {
		t.Fatalf("err = %v", err)
	}
}
