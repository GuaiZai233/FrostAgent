package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestUnreportedBillingReceiptHonorsHideReceipt(t *testing.T) {
	state := &BillingRunState{
		BillingActive:    true,
		TotalBilledMinor: 3,
		LastBalanceMinor: 9997,
		IterationsBilled: 1,
		usage:            core.Usage{PromptTokens: 1500, CompletionTokens: 300, TotalTokens: 1800},
	}
	engine := &Engine{}

	visible := engine.UnreportedBillingReceipt(context.Background(), state)
	if !strings.Contains(visible, "0.03 片雪花") || !strings.Contains(visible, "输入: 1500, 输出: 300") || !strings.Contains(visible, "99.97 片") {
		t.Fatalf("default receipt changed: %s", visible)
	}

	engine.BillingConfig.HideReceipt = true
	if hidden := engine.UnreportedBillingReceipt(context.Background(), state); hidden != "" {
		t.Fatalf("hidden deferred receipt should be empty, got %q", hidden)
	}

	state.WelcomeGranted = true
	welcome := engine.UnreportedBillingReceipt(context.Background(), state)
	if welcome != "🎉 首次对话赠送 100.00 片雪花！" {
		t.Fatalf("hidden deferred receipt should keep only the welcome notice, got %q", welcome)
	}
}
