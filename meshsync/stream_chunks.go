package meshsync

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// forwardChunks reads r until Read returns an error and hands the data to
// publish as strings. It is the read loop shared by log streams and exec
// output. A nil reader, a non-positive size, or a nil publish callback returns
// an error before anything is read or published. Otherwise it returns nil when r
// ends with io.EOF (or an error wrapping it) and the read error otherwise.
//
// Two rules apply:
//
//   - Read data first, error second. Per the io.Reader contract, the n > 0 bytes
//     a Read returns are published before its error is examined: an HTTP body
//     may return its final bytes together with io.EOF, and dropping them loses
//     the end of the stream.
//   - Never split a UTF-8 character across messages. Each message is a JSON
//     string on the wire, and a character cut in two by a read boundary would
//     become two invalid halves that JSON encoding replaces with U+FFFD. See
//     utf8Splitter for how incomplete and invalid bytes are handled.
func forwardChunks(r io.Reader, size int, publish func(string)) error {
	// Reject invalid inputs up front instead of panicking (nil reader/publish)
	// or spinning on zero-byte reads (size <= 0).
	if r == nil {
		return errors.New("nil stream reader")
	}
	if size <= 0 {
		return fmt.Errorf("invalid chunk size %d: must be positive", size)
	}
	if publish == nil {
		return errors.New("nil publish callback")
	}

	buf := make([]byte, size)
	var text utf8Splitter
	for {
		n, err := r.Read(buf)
		if s := text.next(buf[:n]); s != "" {
			publish(s)
		}
		if err != nil {
			// The stream is over for good (EOF, read error, or the reader was
			// closed by a stop request or shutdown): release anything held back.
			if s := text.flush(); s != "" {
				publish(s)
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// utf8Splitter turns bytes read in arbitrary chunks into strings that do not
// end in the middle of a UTF-8 encoded character.
//
// Policy:
//   - A trailing sequence that is a valid but incomplete start of a multi-byte
//     character (at most utf8.UTFMax-1 bytes) is held back and prepended to the
//     next chunk.
//   - Bytes that can never become valid UTF-8 are not held back; they pass
//     through unchanged, in place. JSON transport (the NATS broker) renders them
//     as U+FFFD exactly as before; in-process brokers receive them byte for byte.
//   - flush releases held-back bytes unchanged when the stream ends, whatever
//     the reason, so nothing that was read is silently discarded. A character
//     truncated by the end of the stream therefore still reaches the consumer
//     (as U+FFFD over JSON), marking the truncation.
//
// Joining every string returned by next and flush reproduces the input bytes
// exactly.
type utf8Splitter struct {
	pending []byte
}

// next returns any held-back bytes followed by p, up to the last complete
// character, and holds back an incomplete trailing sequence. It returns "" when
// everything was held back.
func (s *utf8Splitter) next(p []byte) string {
	if len(s.pending) > 0 {
		joined := make([]byte, 0, len(s.pending)+len(p))
		joined = append(joined, s.pending...)
		p = append(joined, p...)
	}
	cut := len(p) - incompleteUTF8Suffix(p)
	s.pending = bytes.Clone(p[cut:])
	return string(p[:cut])
}

// flush returns the held-back bytes, if any, and clears them.
func (s *utf8Splitter) flush() string {
	rest := string(s.pending)
	s.pending = nil
	return rest
}

// incompleteUTF8Suffix returns the length of the trailing bytes of p that start
// a multi-byte UTF-8 sequence cut short by the end of p, or 0 when p ends on a
// character boundary or in bytes that are invalid whatever follows.
func incompleteUTF8Suffix(p []byte) int {
	for i := 1; i < utf8.UTFMax && i <= len(p); i++ {
		if !utf8.RuneStart(p[len(p)-i]) {
			continue
		}
		// utf8.FullRune reports false only for a valid-so-far prefix of a
		// multi-byte sequence; invalid bytes count as a complete (error) rune.
		if utf8.FullRune(p[len(p)-i:]) {
			return 0
		}
		return i
	}
	return 0
}
