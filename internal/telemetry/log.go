package telemetry

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	"drkr.io/sorana/internal/redact"
)

// Identifier is a participant or Matrix identifier. A handler from
// NewLogHandler logs it as a keyed hash; any other handler logs a
// placeholder, never the identifier.
type Identifier string

// LogValue keeps the identifier out of handlers that do not pseudonymise.
func (Identifier) LogValue() slog.Value { return slog.StringValue("[identifier]") }

// Correlation fields every log line carries, empty when unknown.
var correlation = [...]string{"session_id", "turn_id", "response_id", "trace_id", "span_id"}

// NewLogHandler wraps h so that every record carries session_id, turn_id,
// response_id, trace_id and span_id, at its top level, and Identifier
// values are logged as an HMAC-SHA256 under key. A nil key logs them
// unhashed. trace_id and span_id come from the span in the record's
// context. Protobuf messages are logged through redact.Proto, so their
// credentials, keys and conversation text never reach the log.
func NewLogHandler(h slog.Handler, key []byte) slog.Handler {
	return &logHandler{inner: h, key: key}
}

type logHandler struct {
	inner slog.Handler
	key   []byte
	// has marks correlation fields set by WithAttrs before any group.
	has uint8
	// root is inner before the first WithGroup and ops rebuild inner
	// from it, so a grouped handler can still add top-level fields.
	root slog.Handler
	ops  []func(slog.Handler) slog.Handler
}

func (h *logHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	as = h.pseudonymise(as)
	if h.root == nil {
		for _, a := range as {
			c.has |= correlationBit(a.Key)
		}
	} else {
		c.ops = append(h.ops[:len(h.ops):len(h.ops)], func(x slog.Handler) slog.Handler { return x.WithAttrs(as) })
	}
	c.inner = h.inner.WithAttrs(as)
	return &c
}

func (h *logHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	if c.root == nil {
		c.root = h.inner
	}
	c.ops = append(h.ops[:len(h.ops):len(h.ops)], func(x slog.Handler) slog.Handler { return x.WithGroup(name) })
	c.inner = h.inner.WithGroup(name)
	return &c
}

func (h *logHandler) Handle(ctx context.Context, r slog.Record) error {
	has := h.has
	nr := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if h.root == nil {
			has |= correlationBit(a.Key)
		}
		nr.AddAttrs(h.pseudonymiseAttr(a))
		return true
	})
	var missing []slog.Attr
	sc := trace.SpanContextFromContext(ctx)
	for i, k := range correlation {
		if has&(1<<i) != 0 {
			continue
		}
		v := ""
		switch {
		case k == "trace_id" && sc.HasTraceID():
			v = sc.TraceID().String()
		case k == "span_id" && sc.HasSpanID():
			v = sc.SpanID().String()
		}
		missing = append(missing, slog.String(k, v))
	}
	if h.root == nil {
		nr.AddAttrs(missing...)
		return h.inner.Handle(ctx, nr)
	}
	inner := h.root.WithAttrs(missing)
	for _, op := range h.ops {
		inner = op(inner)
	}
	return inner.Handle(ctx, nr)
}

func correlationBit(key string) uint8 {
	for i, k := range correlation {
		if k == key {
			return 1 << i
		}
	}
	return 0
}

func (h *logHandler) pseudonymise(as []slog.Attr) []slog.Attr {
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		out[i] = h.pseudonymiseAttr(a)
	}
	return out
}

func (h *logHandler) pseudonymiseAttr(a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindLogValuer:
		if id, ok := a.Value.Any().(Identifier); ok {
			return slog.String(a.Key, h.hash(id))
		}
	case slog.KindGroup:
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(h.pseudonymise(a.Value.Group())...)}
	case slog.KindAny:
		if m, ok := a.Value.Any().(proto.Message); ok {
			return slog.String(a.Key, redact.Proto(m).String())
		}
	}
	return a
}

func (h *logHandler) hash(id Identifier) string {
	if h.key == nil {
		return string(id)
	}
	m := hmac.New(sha256.New, h.key)
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// saltSize is the per-install log salt's length in bytes.
const saltSize = 32

// LoadSalt reads the per-install log salt at path, creating it with 32
// random bytes, mode 0600 in a 0700 directory, on first use.
func LoadSalt(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("telemetry: salt: %w", err)
		}
		salt := make([]byte, saltSize)
		_, _ = rand.Read(salt)
		f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if cerr == nil {
			_, cerr = f.Write(salt)
			if err := f.Close(); cerr == nil {
				cerr = err
			}
			if cerr != nil {
				return nil, fmt.Errorf("telemetry: salt: %w", cerr)
			}
			return salt, nil
		}
		if !errors.Is(cerr, fs.ErrExist) {
			return nil, fmt.Errorf("telemetry: salt: %w", cerr)
		}
		// Another process created it first.
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("telemetry: salt: %w", err)
	}
	if len(b) < saltSize/2 {
		return nil, fmt.Errorf("telemetry: salt %s is %d bytes; want at least %d", path, len(b), saltSize/2)
	}
	return b, nil
}
