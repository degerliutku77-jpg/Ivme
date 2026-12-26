package gguf

import (
	"bytes"
	"math"
	"testing"
)

func TestExpertShare(t *testing.T) {
	b := (&Builder{}).Str("general.architecture", "qwen3moe").U32("qwen3moe.block_count", 2).U32("qwen3moe.expert_count", 128)
	b.Tensor("token_embd.weight", 100)
	for _, blk := range []string{"blk.0.", "blk.1."} {
		b.Tensor(blk+"attn_q.weight", 50).Tensor(blk+"ffn_gate_exps.weight", 300).Tensor(blk+"ffn_up_exps.weight", 300).
			Tensor(blk+"ffn_down_exps.weight", 300).Tensor(blk+"ffn_gate_shexp.weight", 50)
	}
	b.Tensor("output.weight", 100) // the last one has no measured size
	info, err := Read(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	// 1800 of 100+2*1000 = 2100 measured bytes are experts.
	if math.Abs(info.ExpertShare-1800.0/2100) > 1e-9 || info.ExpertLayers != 2 {
		t.Fatalf("share %v layers %d", info.ExpertShare, info.ExpertLayers)
	}
	dense, _ := Read(bytes.NewReader((&Builder{}).Str("general.architecture", "llama").Tensor("a", 5).Tensor("b", 5).Bytes()))
	if dense.ExpertShare != 0 {
		t.Fatal("dense model has experts")
	}
}
