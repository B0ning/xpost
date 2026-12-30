package imageutil

import (
	"context"
	"testing"
)

func TestBudgetRejectsAndReleasesEstimatedPixels(t *testing.T) {
	budget := NewBudget(16)
	release, err := budget.Reserve(context.Background(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := budget.Reserve(context.Background(), 1); err == nil {
		t.Fatal("budget admitted a request over the byte ceiling")
	}
	release()
	if _, err := budget.Reserve(context.Background(), 4); err != nil {
		t.Fatalf("released budget was not reusable: %v", err)
	}
}
