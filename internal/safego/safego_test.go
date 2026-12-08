package safego

import (
	"sync"
	"testing"
)

func TestRunRecovers(t *testing.T) {
	if Run("boom", func() { panic("boom") }) {
		t.Fatal("Run reported ok after a panic")
	}
	if !Run("fine", func() {}) {
		t.Fatal("Run reported a panic for a clean call")
	}
}

func TestGoRecovers(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	Go("boom", func() {
		defer wg.Done()
		panic("boom")
	})
	wg.Wait() // the process is still alive, so the panic was recovered
}
