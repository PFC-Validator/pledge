package main

import (
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// object is the JSON schema of an object. Properties in required are.
func object(properties map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func text(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func integer(description string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 0, "description": description}
}

// schemaOf derives a message's JSON schema from the descriptor compiled into
// this program, so that what a client reads is what the chain accepts.
func schemaOf(m proto.Message) map[string]any {
	d, err := proto.HybridResolver.FindDescriptorByName(protoreflect.FullName(proto.MessageName(m)))
	if err != nil {
		panic(err)
	}
	return messageSchema(d.(protoreflect.MessageDescriptor))
}

func messageSchema(d protoreflect.MessageDescriptor) map[string]any {
	if d.FullName() == "google.protobuf.Any" {
		return map[string]any{"type": "object"}
	}
	properties := map[string]any{}
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		s := fieldSchema(f)
		if f.IsList() {
			s = map[string]any{"type": "array", "items": s}
		}
		properties[string(f.Name())] = s
	}
	return map[string]any{"type": "object", "title": string(d.FullName()), "properties": properties, "additionalProperties": false}
}

// fieldSchema follows the protobuf JSON mapping. 64-bit integers are strings
// there, and empty bytes and messages can be null.
func fieldSchema(f protoreflect.FieldDescriptor) map[string]any {
	switch f.Kind() {
	case protoreflect.MessageKind:
		s := messageSchema(f.Message())
		s["type"] = []string{"object", "null"}
		return s
	case protoreflect.BytesKind:
		return map[string]any{"type": []string{"string", "null"}, "contentEncoding": "base64"}
	case protoreflect.BoolKind:
		return map[string]any{"type": "boolean"}
	case protoreflect.EnumKind:
		names := make([]string, f.Enum().Values().Len())
		for i := range names {
			names[i] = string(f.Enum().Values().Get(i).Name())
		}
		return map[string]any{"type": "string", "enum": names}
	case protoreflect.Int32Kind, protoreflect.Uint32Kind:
		return map[string]any{"type": "integer"}
	case protoreflect.Int64Kind, protoreflect.Uint64Kind:
		return map[string]any{"type": []string{"string", "integer"}}
	default:
		return map[string]any{"type": "string"}
	}
}
