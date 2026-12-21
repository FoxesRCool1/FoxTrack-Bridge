package lifecycle

import (
	"context"
	"testing"
	"time"
)

func TestRunPreRestartOrderAndPanic(t *testing.T) {
	Reset()
	defer Reset()
	var order []string
	OnPreRestart("a", func(context.Context) { order = append(order, "a") })
	OnPreRestart("b", func(context.Context) { panic("b") })
	OnPreRestart("c", func(context.Context) { order = append(order, "c") })
	RunPreRestart(time.Second)
	if len(order) != 2 || order[0] != "a" || order[1] != "c" {
		t.Fatalf("order = %v, want [a c]", order)
	}
}
