package meshsync

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/pkg/model"
)

// errWrappedEOF is io.EOF wrapped by a reader that breaks the io.Reader contract,
// which requires a plain io.EOF.
var errWrappedEOF = fmt.Errorf("read: %w", io.EOF)

// readStep is one scripted Read result.
type readStep struct {
	data string
	err  error
}

// scriptedReader returns its steps in order, one per Read, then io.EOF. Each
// step's data must fit the caller's buffer.
type scriptedReader struct {
	steps []readStep
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if len(r.steps) == 0 {
		return 0, io.EOF
	}
	step := r.steps[0]
	r.steps = r.steps[1:]
	return copy(p, step.data), step.err
}

func collectChunks(t *testing.T, r io.Reader, size int) ([]string, error) {
	t.Helper()
	var got []string
	err := forwardChunks(r, size, func(s string) {
		if s == "" {
			t.Errorf("publish called with an empty string")
		}
		got = append(got, s)
	})
	return got, err
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Fix 1: the bytes of a Read are published before its error is handled.
func TestForwardChunksPublishesDataBeforeError(t *testing.T) {
	const tailChunk = "tail"
	cases := []struct {
		name    string
		reader  io.Reader
		want    []string
		wantErr error
	}{
		{
			// The confirmed failure: the final bytes arrive together with io.EOF.
			name:   "data returned with io.EOF",
			reader: iotest.DataErrReader(strings.NewReader("only-line\n")),
			want:   []string{"only-line\n"},
		},
		{
			name:   "data returned with a wrapped io.EOF",
			reader: &scriptedReader{steps: []readStep{{data: tailChunk, err: errWrappedEOF}}},
			want:   []string{tailChunk},
		},
		{
			name:   "wrapped io.EOF without data",
			reader: &scriptedReader{steps: []readStep{{err: errWrappedEOF}}},
		},
		{
			name:    "data returned with a read error",
			reader:  &scriptedReader{steps: []readStep{{data: testFirstLine}, {data: tailChunk, err: io.ErrUnexpectedEOF}}},
			want:    []string{testFirstLine, tailChunk},
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:   "empty reads are skipped",
			reader: &scriptedReader{steps: []readStep{{}, {data: "a"}, {}, {data: "b", err: io.EOF}}},
			want:   []string{"a", "b"},
		},
		{
			name:    "error without data publishes nothing",
			reader:  iotest.ErrReader(io.ErrClosedPipe),
			wantErr: io.ErrClosedPipe,
		},
		{
			name:   "EOF after the data, in a separate read",
			reader: &scriptedReader{steps: []readStep{{data: testFirstLine}, {err: io.EOF}}},
			want:   []string{testFirstLine},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := collectChunks(t, tc.reader, 64)
			if err != tc.wantErr {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if !equalStrings(got, tc.want) {
				t.Fatalf("published %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIncompleteUTF8Suffix(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{name: "empty", in: "", want: 0},
		{name: "ascii", in: "abc", want: 0},
		{name: "complete 2-byte", in: "aé", want: 0},
		{name: "complete 3-byte", in: "a✓", want: 0},
		{name: "complete 4-byte", in: "a😀", want: 0},
		{name: "1 of 2 bytes", in: "a\xc3", want: 1},
		{name: "1 of 3 bytes", in: "a\xe2", want: 1},
		{name: "2 of 3 bytes", in: "a\xe2\x9c", want: 2},
		{name: "1 of 4 bytes", in: "a\xf0", want: 1},
		{name: "2 of 4 bytes", in: "a\xf0\x9f", want: 2},
		{name: "3 of 4 bytes", in: "a\xf0\x9f\x98", want: 3},
		{name: "only an incomplete prefix", in: "\xf0\x9f\x98", want: 3},
		{name: "lone continuation byte", in: "a\x80", want: 0},
		{name: "three continuation bytes", in: "\x80\x80\x80", want: 0},
		{name: "never-valid byte", in: "a\xff", want: 0},
		{name: "surrogate prefix is invalid", in: "a\xed\xa0", want: 0},
		{name: "above U+10FFFF prefix is invalid", in: "a\xf4\x90", want: 0},
		{name: "prefix broken by ASCII", in: "\xe2a", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := incompleteUTF8Suffix([]byte(tc.in)); got != tc.want {
				t.Fatalf("incompleteUTF8Suffix(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// splitInto returns in cut into consecutive chunks of size bytes (the last may
// be shorter), as successive reads would deliver it.
func splitInto(in string, size int) []readStep {
	var steps []readStep
	for len(in) > size {
		steps = append(steps, readStep{data: in[:size]})
		in = in[size:]
	}
	return append(steps, readStep{data: in, err: io.EOF})
}

// Fix 2: valid UTF-8 is never split across messages, whatever the read size.
func TestForwardChunksKeepsUTF8CharactersWhole(t *testing.T) {
	in := "ascii é ✓ 😀 mixed: ab😀é✓\n"
	for size := 1; size <= len(in); size++ {
		got, err := collectChunks(t, &scriptedReader{steps: splitInto(in, size)}, len(in))
		if err != nil {
			t.Fatalf("size %d: err = %v", size, err)
		}
		for _, s := range got {
			if !utf8.ValidString(s) {
				t.Fatalf("size %d: published invalid UTF-8 %q", size, s)
			}
		}
		if joined := strings.Join(got, ""); joined != in {
			t.Fatalf("size %d: joined %q, want %q", size, joined, in)
		}
	}
}

// Invalid bytes pass through unchanged and in place; bytes are never lost,
// duplicated or reordered, and at most utf8.UTFMax-1 bytes are held back.
func TestForwardChunksPassesInvalidBytesThrough(t *testing.T) {
	inputs := []string{
		"bin\xff\xfe\x00data",
		"lone\x80continuation",
		"broken\xe2\x9cprefix",
		"latin1 caf\xe9 au lait",
		"\xff\xe2\x9c\x93\xf0", // invalid, then ✓, then a truncated prefix at the end
	}
	for _, in := range inputs {
		for size := 1; size <= len(in); size++ {
			got, err := collectChunks(t, &scriptedReader{steps: splitInto(in, size)}, len(in))
			if err != nil {
				t.Fatalf("%q size %d: err = %v", in, size, err)
			}
			if joined := strings.Join(got, ""); joined != in {
				t.Fatalf("%q size %d: joined %q, want the input byte for byte", in, size, joined)
			}
		}
	}

	var s utf8Splitter
	for _, b := range []byte("\xf0\x9f\x98") {
		if out := s.next([]byte{b}); out != "" {
			t.Fatalf("an incomplete prefix was published early: %q", out)
		}
		if len(s.pending) > utf8.UTFMax-1 {
			t.Fatalf("held back %d bytes, want at most %d", len(s.pending), utf8.UTFMax-1)
		}
	}
	if out := s.next([]byte{0x80}); out != "😀" {
		t.Fatalf("completed character = %q, want %q", out, "😀")
	}
}

// A character cut short when the stream ends is published as-is - at EOF, on a
// read error, and when the reader is closed - rather than discarded.
func TestForwardChunksPublishesHeldBytesWhenStreamEnds(t *testing.T) {
	const truncatedCheckmarkChunk = "ok\xe2\x9c"
	cases := []struct {
		name    string
		steps   []readStep
		want    []string
		wantErr error
	}{
		{
			name:  "EOF in a separate read",
			steps: []readStep{{data: truncatedCheckmarkChunk}, {err: io.EOF}},
			want:  []string{"ok", "\xe2\x9c"},
		},
		{
			name:  "EOF together with the last bytes",
			steps: []readStep{{data: truncatedCheckmarkChunk, err: io.EOF}},
			want:  []string{"ok", "\xe2\x9c"},
		},
		{
			name:    "read error",
			steps:   []readStep{{data: "ok\xf0\x9f"}, {err: io.ErrUnexpectedEOF}},
			want:    []string{"ok", "\xf0\x9f"},
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:  "wrapped EOF in a separate read",
			steps: []readStep{{data: truncatedCheckmarkChunk}, {err: errWrappedEOF}},
			want:  []string{"ok", "\xe2\x9c"},
		},
		{
			// Stop and shutdown close the stream, which surfaces as a read error.
			name:    "closed by stop or shutdown",
			steps:   []readStep{{data: "\xc3"}, {err: io.ErrClosedPipe}},
			want:    []string{"\xc3"},
			wantErr: io.ErrClosedPipe,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := collectChunks(t, &scriptedReader{steps: tc.steps}, 64)
			if err != tc.wantErr {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if !equalStrings(got, tc.want) {
				t.Fatalf("published %q, want %q", got, tc.want)
			}
		})
	}
}

// decodeWireText returns the LogObject data or exec output of msg as a consumer of
// the NATS broker receives it: meshkit's nats.Publish sends json.Marshal(msg).
func decodeWireText(t *testing.T, msg *broker.Message) string {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded struct {
		Object json.RawMessage
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, isLog := msg.Object.(*model.LogObject); isLog {
		var obj model.LogObject
		if err := json.Unmarshal(decoded.Object, &obj); err != nil {
			t.Fatalf("json.Unmarshal LogObject: %v", err)
		}
		return obj.Data
	}
	var out string
	if err := json.Unmarshal(decoded.Object, &out); err != nil {
		t.Fatalf("json.Unmarshal exec output: %v", err)
	}
	return out
}

func TestForwardChunksInvalidInputsReturnError(t *testing.T) {
	cases := []struct {
		name    string
		reader  io.Reader
		size    int
		publish func(string)
		wantErr string
	}{
		{
			name:    "nil reader",
			reader:  nil,
			size:    64,
			publish: func(string) {},
			wantErr: "nil stream reader",
		},
		{
			name:    "zero size",
			reader:  strings.NewReader("hello"),
			size:    0,
			publish: func(string) {},
			wantErr: "invalid chunk size 0",
		},
		{
			name:    "negative size",
			reader:  strings.NewReader("hello"),
			size:    -8,
			publish: func(string) {},
			wantErr: "invalid chunk size -8",
		},
		{
			name:    "nil publish",
			reader:  strings.NewReader("hello"),
			size:    64,
			publish: nil,
			wantErr: "nil publish callback",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := forwardChunks(tc.reader, tc.size, tc.publish)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("forwardChunks(%s) error = %v, want containing %q", tc.name, err, tc.wantErr)
			}
		})
	}
}
