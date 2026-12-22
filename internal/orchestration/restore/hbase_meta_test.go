package restore

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

// metaLocation builds a /hbase/meta-region-server value the way HBase's RecoverableZooKeeper writes it.
func metaLocation(state *uint64, withZKMetadata bool) []byte {
	var server []byte
	server = protowire.AppendTag(server, 1, protowire.BytesType)
	server = protowire.AppendString(server, "hbase-rs-0")
	server = protowire.AppendTag(server, 2, protowire.VarintType)
	server = protowire.AppendVarint(server, 16020)

	msg := protowire.AppendTag(nil, 1, protowire.BytesType)
	msg = protowire.AppendBytes(msg, server)
	msg = protowire.AppendTag(msg, 2, protowire.VarintType)
	msg = protowire.AppendVarint(msg, 0)
	if state != nil {
		msg = protowire.AppendTag(msg, metaStateFieldNumber, protowire.VarintType)
		msg = protowire.AppendVarint(msg, *state)
	}
	data := append([]byte(pbMagic), msg...)
	if !withZKMetadata {
		return data
	}
	id := []byte("12345@master-0-salt0123")
	header := make([]byte, zkMetadataHeaderLength)
	header[0] = zkMetadataMagic
	binary.BigEndian.PutUint32(header[1:], 23)
	return append(append(header, id...), data...)
}

func TestMetaRegionOpen(t *testing.T) {
	opening, open, closed := uint64(2), uint64(regionStateOpen), uint64(6)
	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{name: "opening", data: metaLocation(&opening, true), want: false},
		{name: "open", data: metaLocation(&open, true), want: true},
		{name: "closed", data: metaLocation(&closed, true), want: false},
		{name: "no state means open", data: metaLocation(nil, true), want: true},
		{name: "without Zookeeper metadata", data: metaLocation(&open, false), want: true},
		{name: "empty", data: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := metaRegionOpen(tt.data)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMetaRegionOpen_Malformed(t *testing.T) {
	_, err := metaRegionOpen([]byte{zkMetadataMagic, 0, 0})
	require.Error(t, err)

	_, err = metaRegionOpen([]byte{zkMetadataMagic, 0, 0, 0, 99, 'x'})
	require.Error(t, err)

	_, err = metaRegionOpen(append([]byte(pbMagic), 0x18))
	require.Error(t, err)
}
