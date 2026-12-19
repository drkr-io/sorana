// Package redact keeps secrets and conversation text out of logs, errors,
// timelines and spans. Fields marked with the protobuf option
// debug_redact (credentials, media keys, transcripts and Response text)
// print as Placeholder; protobuf-go's own String ignores that option.
package redact

import (
	"fmt"
	"log/slog"
	"net/url"
	"runtime"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Placeholder is what a redacted value prints as.
const Placeholder = "[redacted]"

// Message prints a protobuf message with its debug_redact fields
// replaced by Placeholder, for every fmt verb and as a slog value.
type Message struct {
	m proto.Message
}

// Proto wraps m for printing. The message is copied only when printed.
func Proto(m proto.Message) Message { return Message{m: m} }

// String renders the redacted message in the protobuf text format.
func (p Message) String() string {
	if p.m == nil || !p.m.ProtoReflect().IsValid() {
		return "<nil>"
	}
	c := proto.Clone(p.m)
	scrub(c.ProtoReflect())
	return prototext.MarshalOptions{}.Format(c)
}

// Format prints String for every verb, so %v, %+v and %#v are redacted.
func (p Message) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(p.String())) }

// LogValue returns String.
func (p Message) LogValue() slog.Value { return slog.StringValue(p.String()) }

// sensitive reports whether fd carries the debug_redact option.
func sensitive(fd protoreflect.FieldDescriptor) bool {
	o, ok := fd.Options().(*descriptorpb.FieldOptions)
	return ok && o.GetDebugRedact()
}

// scrub replaces m's debug_redact fields, recursively. Fields are collected
// before they are changed: m must not change while it is ranged over.
func scrub(m protoreflect.Message) {
	type field struct {
		fd protoreflect.FieldDescriptor
		v  protoreflect.Value
	}
	var fs []field
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		fs = append(fs, field{fd, v})
		return true
	})
	for _, f := range fs {
		fd := f.fd
		switch {
		case sensitive(fd):
			redactField(m, fd, f.v)
		case fd.IsList() && fd.Message() != nil:
			l := f.v.List()
			for i := range l.Len() {
				scrub(l.Get(i).Message())
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			f.v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
				scrub(v.Message())
				return true
			})
		case !fd.IsList() && !fd.IsMap() && fd.Message() != nil:
			scrub(f.v.Message())
		}
	}
}

// redactField replaces a set debug_redact field: strings and bytes,
// alone or repeated, become Placeholder, so the reader sees that a value
// was there; any other field is cleared.
func redactField(m protoreflect.Message, fd protoreflect.FieldDescriptor, v protoreflect.Value) {
	var ph protoreflect.Value
	switch fd.Kind() {
	case protoreflect.StringKind:
		ph = protoreflect.ValueOfString(Placeholder)
	case protoreflect.BytesKind:
		ph = protoreflect.ValueOfBytes([]byte(Placeholder))
	default:
		m.Clear(fd)
		return
	}
	switch {
	case fd.IsMap():
		m.Clear(fd)
	case fd.IsList():
		l := v.List()
		for i := range l.Len() {
			l.Set(i, ph)
		}
	default:
		m.Set(fd, ph)
	}
}

// URL returns raw as scheme://host/path, without user info, query or
// fragment, any of which may carry a credential. A value that is not an
// absolute URL returns Placeholder.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Placeholder
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// Panic describes a recovered panic value without printing it: a panic
// value may hold whatever the panicking code had at hand, conversation
// text included. Runtime errors keep their message, which names only
// types and indices; any other value is reported by type.
func Panic(r any) string {
	if e, ok := r.(runtime.Error); ok {
		return e.Error()
	}
	return fmt.Sprintf("panic value of type %T", r)
}
