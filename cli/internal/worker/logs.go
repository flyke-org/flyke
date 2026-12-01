package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/flyke-org/flyke/api/gen/flyke/worker/v1"
)

const (
	maxLogBuffer = 50_000
	logBatch     = 500
	logInterval  = 200 * time.Millisecond
)

type seqKey struct {
	work    string
	attempt int32
}

// logShipper buffers log records and pushes them in batches; it keeps them
// across control-plane outages (up to maxLogBuffer, oldest dropped first).
type logShipper struct {
	push   func(context.Context, []*workerv1.LogRecord) error
	logger *slog.Logger

	mu  sync.Mutex
	buf []*workerv1.LogRecord
	seq map[seqKey]int64
	// flushing serialises pushes so records keep their order.
	flushing sync.Mutex
}

func newLogShipper(push func(context.Context, []*workerv1.LogRecord) error, logger *slog.Logger) *logShipper {
	return &logShipper{push: push, logger: logger, seq: map[seqKey]int64{}}
}

// Add records one line of an attempt, after redaction.
func (s *logShipper) Add(runID, workID string, attempt int32, level, message, fieldsJSON, stream string, r *redactor) {
	if r != nil {
		message = r.Redact(message)
		fieldsJSON = r.Redact(fieldsJSON)
	}
	if stream == "" {
		stream = "log"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := seqKey{workID, attempt}
	s.seq[k]++
	s.buf = append(s.buf, &workerv1.LogRecord{
		RunId: runID, WorkId: workID, Attempt: attempt, Seq: s.seq[k],
		Time: timestamppb.Now(), Level: level, Message: message, FieldsJson: fieldsJSON, Stream: stream,
	})
	if over := len(s.buf) - maxLogBuffer; over > 0 {
		s.buf = append(s.buf[:0:0], s.buf[over:]...)
	}
}

// Forget drops the sequence counter of a finished attempt.
func (s *logShipper) Forget(workID string, attempt int32) {
	s.mu.Lock()
	delete(s.seq, seqKey{workID, attempt})
	s.mu.Unlock()
}

// Run flushes every logInterval until ctx is done, then flushes once more.
func (s *logShipper) Run(ctx context.Context) {
	t := time.NewTicker(logInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.Flush(fctx)
			cancel()
			return
		case <-t.C:
			s.Flush(ctx)
		}
	}
}

// Flush pushes everything buffered. On failure the batch is kept for the next try.
func (s *logShipper) Flush(ctx context.Context) {
	s.flushing.Lock()
	defer s.flushing.Unlock()
	for {
		s.mu.Lock()
		n := min(logBatch, len(s.buf))
		batch := append([]*workerv1.LogRecord(nil), s.buf[:n]...)
		s.buf = s.buf[n:]
		s.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		if err := s.push(ctx, batch); err != nil {
			s.mu.Lock()
			s.buf = append(batch, s.buf...)
			s.mu.Unlock()
			s.logger.Debug("log push failed, will retry", "err", err)
			return
		}
	}
}

// redactor masks the sensitive secret values a task has read. Values shorter
// than minSecretLen are not masked: masking every "a" or "1" would garble
// logs while protecting nothing.
type redactor struct {
	mu     sync.Mutex
	values []string
}

const (
	minSecretLen = 4
	secretMask   = "********"
)

func (r *redactor) Add(v string) {
	if utf8.RuneCountInString(v) < minSecretLen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Also the JSON-escaped form, as it appears inside structured fields
	// (serialised by Python's json.dumps).
	for _, s := range []string{v, pyJSONEscape(v)} {
		found := false
		for _, have := range r.values {
			if have == s {
				found = true
				break
			}
		}
		if !found {
			r.values = append(r.values, s)
		}
	}
	sort.SliceStable(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

func (r *redactor) Redact(text string) string {
	if r == nil || text == "" {
		return text
	}
	r.mu.Lock()
	values := r.values
	r.mu.Unlock()
	for _, v := range values {
		text = strings.ReplaceAll(text, v, secretMask)
	}
	return text
}

// pyJSONEscape escapes s the way Python's json.dumps does inside a string
// (ensure_ascii=True), without the surrounding quotes.
func pyJSONEscape(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case c < 0x20 || (c >= 0x7f && c < 0x10000):
				if c == 0x7f {
					b.WriteRune(c)
				} else {
					fmt.Fprintf(&b, `\u%04x`, c)
				}
			case c >= 0x10000:
				c -= 0x10000
				fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(c>>10), 0xdc00+(c&0x3ff))
			default:
				b.WriteRune(c)
			}
		}
	}
	return b.String()
}
