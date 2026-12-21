package restore

import (
	"encoding/binary"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

// Encoding of /hbase/meta-region-server, mirroring HBase's ZKMetadata and ProtobufUtil.parseMetaRegionStateFrom.
const (
	zkMetadataMagic        = 0xFF
	zkMetadataHeaderLength = 5 // magic byte + big-endian int32 id length
	pbMagic                = "PBUF"
	metaStateFieldNumber   = 3 // MetaRegionServer.state
	regionStateOpen        = 3 // RegionState.State.OPEN
)

// metaRegionOpen reports whether the /hbase/meta-region-server value says hbase:meta is OPEN.
// The master rewrites this znode on every meta state change, so it exists while meta is still OPENING.
func metaRegionOpen(data []byte) (bool, error) {
	payload, err := stripZKMetadata(data)
	if err != nil {
		return false, err
	}
	if len(payload) == 0 {
		return false, nil
	}
	if len(payload) < len(pbMagic) || string(payload[:len(pbMagic)]) != pbMagic {
		// Pre-protobuf values carry only a server name; HBase reads them as OPEN.
		return true, nil
	}
	state, found, err := varintField(payload[len(pbMagic):], metaStateFieldNumber)
	if err != nil {
		return false, fmt.Errorf("failed to parse hbase:meta location: %w", err)
	}
	// HBase treats a value without a state as OPEN.
	return !found || state == regionStateOpen, nil
}

func stripZKMetadata(data []byte) ([]byte, error) {
	if len(data) == 0 || data[0] != zkMetadataMagic {
		return data, nil
	}
	if len(data) < zkMetadataHeaderLength {
		return nil, errors.New("truncated Zookeeper metadata header")
	}
	payload := data[zkMetadataHeaderLength:]
	idLength := binary.BigEndian.Uint32(data[1:zkMetadataHeaderLength])
	if uint64(idLength) > uint64(len(payload)) {
		return nil, fmt.Errorf("invalid Zookeeper metadata id length %d", idLength)
	}
	return payload[idLength:], nil
}

func varintField(msg []byte, field protowire.Number) (uint64, bool, error) {
	for len(msg) > 0 {
		num, typ, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return 0, false, protowire.ParseError(n)
		}
		msg = msg[n:]
		if num == field && typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(msg)
			if m < 0 {
				return 0, false, protowire.ParseError(m)
			}
			return v, true, nil
		}
		m := protowire.ConsumeFieldValue(num, typ, msg)
		if m < 0 {
			return 0, false, protowire.ParseError(m)
		}
		msg = msg[m:]
	}
	return 0, false, nil
}
