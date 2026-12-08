package prototextlight

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/descriptorpb"
	"k8s.io/utils/ptr"
)

func TestMarshalWithStandardProtobufParser(t *testing.T) {
	type options struct {
		Packed *bool `prototext:"packed,omitempty"`
	}
	type field struct {
		Name    string   `prototext:"name"`
		Number  *int32   `prototext:"number,omitempty"`
		Label   string   `prototext:"label,enum"`
		Type    string   `prototext:"type,enum"`
		Default *string  `prototext:"default_value,omitempty"`
		Options *options `prototext:"options,omitempty"`
	}
	type message struct {
		Name   string  `prototext:"name"`
		Fields []field `prototext:"field"`
	}
	type file struct {
		Name       string    `prototext:"name"`
		Dependency []string  `prototext:"dependency"`
		Messages   []message `prototext:"message_type"`
		Omitted    string    `prototext:"syntax,omitempty"`
		Ignored    string    `prototext:"-"`
	}
	config := file{
		Name:       "config\"\\\n\t\x00Привет.proto",
		Dependency: []string{"first.proto", "second.proto"},
		Messages: []message{{Name: "Config", Fields: []field{{
			Name: "value", Number: ptr.To(int32(0)), Label: "LABEL_OPTIONAL", Type: "TYPE_STRING",
			Default: ptr.To(""), Options: &options{Packed: ptr.To(false)},
		}}}},
		Ignored: "must not be serialized",
	}
	data, err := Marshal(&config)
	require.NoError(t, err)
	require.NotContains(t, string(data), "syntax:")
	require.NotContains(t, string(data), "must not be serialized")
	require.Contains(t, string(data), "label: LABEL_OPTIONAL")
	var parsed descriptorpb.FileDescriptorProto
	require.NoError(t, prototext.Unmarshal(data, &parsed), "%s", data)
	require.Equal(t, config.Name, parsed.GetName())
	require.Equal(t, config.Dependency, parsed.GetDependency())
	actual := parsed.GetMessageType()[0].GetField()[0]
	require.NotNil(t, actual.Number, "explicit zero must retain protobuf presence")
	require.Zero(t, actual.GetNumber())
	require.NotNil(t, actual.DefaultValue)
	require.Empty(t, actual.GetDefaultValue())
	require.NotNil(t, actual.GetOptions().Packed)
	require.False(t, actual.GetOptions().GetPacked())
	require.Equal(t, descriptorpb.FieldDescriptorProto_TYPE_STRING, actual.GetType())
}

func TestMarshalErrors(t *testing.T) {
	for name, config := range map[string]any{
		"root": 7,
		"field name": struct {
			Value string `prototext:"Not a field"`
		}{},
		"option": struct {
			Value string `prototext:"Value,unknown"`
		}{},
		"enum injection": struct {
			Value string `prototext:"Value,enum"`
		}{"ENUM\nOther: true"},
		"enum type": struct {
			Value bool `prototext:"Value,enum"`
		}{},
		"map": struct {
			Value map[string]string `prototext:"Value"`
		}{map[string]string{"key": "value"}},
		"utf8": struct {
			Value string `prototext:"Value"`
		}{string([]byte{0xff})},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := Marshal(config)
			require.Error(t, err)
			require.Nil(t, data)
		})
	}
}

func TestMarshalRejectsUntaggedFields(t *testing.T) {
	config := struct {
		Included string `prototext:"Name"`
		Internal map[string]any
		Callback func()
	}{Included: "config", Internal: map[string]any{"value": 1}, Callback: func() {}}
	data, err := Marshal(config)
	require.ErrorContains(t, err, "missing tag for")
	require.ErrorContains(t, err, ".Internal")
	require.Nil(t, data)
}

func TestMarshalNilAndCycles(t *testing.T) {
	type node struct {
		Next *node `prototext:"Next,omitempty"`
	}
	var absent *node
	data, err := Marshal(absent)
	require.NoError(t, err)
	require.Nil(t, data)
	cyclic := &node{}
	cyclic.Next = cyclic
	_, err = Marshal(cyclic)
	require.ErrorContains(t, err, "maximum message depth")
}
