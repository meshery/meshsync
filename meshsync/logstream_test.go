package meshsync

import (
	"testing"

	"github.com/meshery/meshsync/pkg/model"
)

func TestPodLogOptionsTailLines(t *testing.T) {
	cases := []struct {
		name      string
		tailLines int64
		want      *int64
	}{
		{name: "unset returns the whole log", tailLines: 0, want: nil},
		{name: "negative is treated as unset", tailLines: -1, want: nil},
		{name: "positive limits the history", tailLines: 100, want: int64Ptr(100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := podLogOptions(model.LogRequest{Container: "app", Follow: true, TailLines: tc.tailLines})
			if (opts.TailLines == nil) != (tc.want == nil) || (opts.TailLines != nil && *opts.TailLines != *tc.want) {
				t.Fatalf("TailLines = %v, want %v", deref(opts.TailLines), deref(tc.want))
			}
			if opts.Container != "app" || !opts.Follow || !opts.Timestamps {
				t.Fatalf("unexpected options: %+v", opts)
			}
		})
	}
}

func TestPodLogOptionsDoesNotAliasRequest(t *testing.T) {
	req := model.LogRequest{TailLines: 10}
	opts := podLogOptions(req)
	req.TailLines = 20
	if *opts.TailLines != 10 {
		t.Fatalf("TailLines = %d, want 10", *opts.TailLines)
	}
}

func int64Ptr(v int64) *int64 { return &v }

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
