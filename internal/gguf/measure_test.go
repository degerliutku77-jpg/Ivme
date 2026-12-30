package gguf

import (
	"os"
	"path/filepath"
	"testing"
)

// A model in two files, with a lookup table alone in the second one.
func TestMeasure(t *testing.T) {
	dir := t.TempDir()
	head := func() *Builder {
		return (&Builder{}).Str("general.architecture", "qwen4exp").U32("qwen4exp.block_count", 3).U32("qwen4exp.expert_count", 256)
	}
	a := head().Tensor("token_embd.weight", 96)
	a.Tensor("blk.0.ssm_out.weight", 64).Tensor("blk.0.ffn_up_exps.weight", 320)
	a.Tensor("blk.1.attn_k.weight", 64).Tensor("blk.1.ffn_up_exps.weight", 320)
	b := head().Tensor("blk.2.attn_k.weight", 64).Tensor("blk.2.ssm_out.weight", 64).Tensor("blk.2.ffn_up_exps.weight", 320)
	b.Tensor("per_layer_token_embd.weight", 6400)
	paths := []string{filepath.Join(dir, "1.gguf"), filepath.Join(dir, "2.gguf")}
	// The builder writes headers only: add the data.
	os.WriteFile(paths[0], append(a.Bytes(), make([]byte, 864)...), 0o644)
	os.WriteFile(paths[1], append(b.Bytes(), make([]byte, 6848)...), 0o644)
	w, err := Measure(paths)
	if err != nil {
		t.Fatal(err)
	}
	want := Weights{Total: 7712, Experts: 960, Table: 6400, ExpertLayers: 3, KVLayers: 2}
	if w != want {
		t.Fatalf("got %+v, want %+v", w, want)
	}
	if _, err := Measure([]string{paths[0], filepath.Join(dir, "gone.gguf")}); err == nil {
		t.Fatal("a missing file is not an error")
	}
}
