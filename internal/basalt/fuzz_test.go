package basalt

import (
	"io"
	"strings"
	"testing"
)

func FuzzSSEReader(f *testing.F) {
	f.Add("data: {\"a\":1}\n\n: keep-alive\n\ndata: [DONE]\n\n")
	f.Add("event: state\ndata: x\ndata: y\n\n")
	f.Add(":\n\n\n\ndata")
	f.Fuzz(func(t *testing.T, s string) {
		r := newSSEReader(strings.NewReader(s))
		for i := 0; i < len(s)+2; i++ {
			if _, err := r.Next(); err != nil {
				if err != io.EOF && !strings.Contains(err.Error(), "token too long") {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
		}
		t.Fatal("reader did not terminate")
	})
}
