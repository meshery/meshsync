package config

import (
	"testing"
	"time"
)

func TestParseReconcileInterval(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{name: "disabled", value: "0", want: 0},
		{name: "minimum enabled", value: "5m", want: MinimumReconcileInterval},
		{name: "above minimum", value: "10m", want: 10 * time.Minute},
		{name: "negative", value: "-1m", wantErr: true},
		{name: "below minimum", value: "4m59s", wantErr: true},
		{name: "malformed", value: "not-a-duration", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseReconcileInterval(test.value)
			if test.wantErr {
				if err == nil {
					t.Fatalf("ParseReconcileInterval(%q) returned no error", test.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseReconcileInterval(%q) returned error: %v", test.value, err)
			}
			if got != test.want {
				t.Errorf("ParseReconcileInterval(%q) = %s, want %s", test.value, got, test.want)
			}
		})
	}
}
