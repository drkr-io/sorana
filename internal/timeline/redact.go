package timeline

import (
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// textFields names the sorana.v1 string fields that carry conversation
// text: transcripts, Response text and Delivery report text.
var textFields = map[protoreflect.Name]bool{
	"text":              true,
	"heard_prefix":      true,
	"unheard_remainder": true,
}

// Redact returns a copy of m with every text field and every field marked
// debug_redact cleared, and the cleared strings' Shapes in a fixed order:
// fields in declaration order, depth first.
func Redact(m proto.Message) (proto.Message, []Shape) {
	c := proto.Clone(m)
	var shapes []Shape
	walk(c.ProtoReflect(), func(s string) string {
		shapes = append(shapes, ShapeOf(s))
		return ""
	})
	return c, shapes
}

// Restore fills the fields Redact cleared in m with placeholders of
// shapes, in the same order. Fields beyond shapes stay empty.
func Restore(m proto.Message, shapes []Shape) {
	walk(m.ProtoReflect(), func(string) string {
		if len(shapes) == 0 {
			return ""
		}
		s := Placeholder(shapes[0])
		shapes = shapes[1:]
		return s
	})
}

// walk replaces each redacted string field of m with f of its value and
// clears redacted bytes fields. It visits the same fields before and
// after the replacement: implicit-presence strings always, oneof members
// only when set (an emptied one stays set).
func walk(m protoreflect.Message, f func(string) string) {
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if fd.ContainingOneof() != nil && !m.Has(fd) {
			continue
		}
		redacted := isRedacted(fd)
		switch {
		case fd.IsMap():
			// No sorana.v1 map holds text.
		case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
			if fd.IsList() {
				l := m.Get(fd).List()
				for j := range l.Len() {
					walk(l.Get(j).Message(), f)
				}
			} else if m.Has(fd) {
				walk(m.Get(fd).Message(), f)
			}
		case !redacted:
		case fd.Kind() == protoreflect.StringKind && fd.IsList():
			l := m.Get(fd).List()
			for j := range l.Len() {
				l.Set(j, protoreflect.ValueOfString(f(l.Get(j).String())))
			}
		case fd.Kind() == protoreflect.StringKind:
			m.Set(fd, protoreflect.ValueOfString(f(m.Get(fd).String())))
		case fd.Kind() == protoreflect.BytesKind:
			m.Clear(fd)
		}
	}
}

func isRedacted(fd protoreflect.FieldDescriptor) bool {
	if fd.Kind() == protoreflect.StringKind && textFields[fd.Name()] {
		return true
	}
	o, ok := fd.Options().(*descriptorpb.FieldOptions)
	return ok && o.GetDebugRedact()
}
