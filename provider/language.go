package provider

import (
	"context"
	"sync/atomic"
)

// LanguageHint is a Session's language for providers that take one: the
// language from call.accept, call.dial or Attach, a session.set_language,
// or the language detected from the first segment. It is empty while the
// Session runs on the configured default, so providers keep detecting.
// It is safe for concurrent use.
type LanguageHint struct {
	v atomic.Pointer[string]
}

// Set replaces the hint with a BCP 47 language tag.
func (h *LanguageHint) Set(lang string) {
	if h != nil {
		h.v.Store(&lang)
	}
}

// Get returns the BCP 47 tag; "" for none or a nil hint.
func (h *LanguageHint) Get() string {
	if h == nil {
		return ""
	}
	if p := h.v.Load(); p != nil {
		return *p
	}
	return ""
}

type languageKey struct{}

// WithLanguageHint returns ctx carrying h to the providers a Session opens
// under it.
func WithLanguageHint(ctx context.Context, h *LanguageHint) context.Context {
	return context.WithValue(ctx, languageKey{}, h)
}

// LanguageHintOf returns the hint ctx carries, nil if none.
func LanguageHintOf(ctx context.Context) *LanguageHint {
	h, _ := ctx.Value(languageKey{}).(*LanguageHint)
	return h
}
