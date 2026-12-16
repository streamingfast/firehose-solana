package pbsol

import (
	"strings"
	"testing"

	pbfirehose "github.com/streamingfast/pbgo/firehose"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestFirehoseAnnotations(t *testing.T) {
	block := (&Block{}).ProtoReflect().Descriptor()
	assert.True(t, proto.GetExtension(block.Options(), pbfirehose.E_Block).(bool), "Block must be annotated firehose.block")

	tests := []struct {
		path      string
		extension protoreflect.ExtensionType
		want      any
	}{
		{"transactions", pbfirehose.E_Transactions, true},
		{"transactions.transaction.message.instructions", pbfirehose.E_Element, "instruction"},
		{"transactions.meta.inner_instructions.instructions", pbfirehose.E_Element, "inner_instruction"},
		{"transactions.meta.log_messages", pbfirehose.E_Element, "log"},
		{"transactions.meta.compute_units_consumed", pbfirehose.E_Quantity, "compute_unit"},
		{"transactions.meta.fee", pbfirehose.E_Quantity, "fee"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			field := resolveField(t, block, tt.path)
			assert.Equal(t, tt.want, proto.GetExtension(field.Options(), tt.extension))
		})
	}
}

func resolveField(t *testing.T, msg protoreflect.MessageDescriptor, path string) protoreflect.FieldDescriptor {
	t.Helper()

	var field protoreflect.FieldDescriptor
	for name := range strings.SplitSeq(path, ".") {
		require.NotNil(t, msg, "path %q: %q is not reachable through a message", path, name)
		field = msg.Fields().ByName(protoreflect.Name(name))
		require.NotNil(t, field, "path %q: field %q not found", path, name)
		msg = field.Message()
	}
	return field
}
