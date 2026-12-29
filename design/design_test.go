package design

import (
	"sync"
	"testing"

	"github.com/CaliLuke/loom/eval"
)

// Loom evaluates the registered design in place, including under go test -count.
var validateDesign = sync.OnceValue(eval.RunDSL)

func TestDesign(t *testing.T) {
	if err := validateDesign(); err != nil {
		t.Fatal(err)
	}
}
