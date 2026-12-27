package indexer

import (
	"testing"

	"github.com/zenon-network/go-zenon/chain/nom"
	"github.com/zenon-network/go-zenon/common/types"
	"github.com/zenon-network/go-zenon/rpc/api"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

func TestContractCallFailed(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{"success", []byte{0, 0, 0, 0, 0, 0, 0, 1}, false},
		{"rolled back", []byte{0, 0, 0, 0, 0, 0, 0, 2}, true},
		{"no status", nil, false},
		{"unexpected length", []byte{2}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := &api.AccountBlock{AccountBlock: nom.AccountBlock{Data: tt.data}}
			if got := contractCallFailed(block); got != tt.want {
				t.Errorf("contractCallFailed(%x) = %v, want %v", tt.data, got, tt.want)
			}
		})
	}
}

// Selectors are pinned to the ones go-zenon-v1 publishes, so a typo in the
// locally defined ABIs cannot silently stop these calls from decoding.
func TestV1OnlyCallsDecode(t *testing.T) {
	id := types.HexToHashPanic("00000000000000000000000000000000000000000000000000000000000000aa")
	dest := types.ParseAddressPanic(models.PillarAddress)

	tests := []struct {
		contract, method string
		selector         [4]byte
		encode           func() ([]byte, error)
	}{
		{models.PtlcAddress, "Create", [4]byte{0x22, 0xce, 0xc8, 0xee}, func() ([]byte, error) {
			return ptlcABI.EncodeFunction("Create", []interface{}{int64(1), uint8(0), []byte{1}, dest})
		}},
		{models.PtlcAddress, "CreateWithReclaimLock", [4]byte{0x58, 0x9d, 0x76, 0x0a}, func() ([]byte, error) {
			return ptlcABI.EncodeFunction("CreateWithReclaimLock", []interface{}{int64(1), uint8(0), []byte{1}, dest, uint8(1), []byte{2}})
		}},
		{models.PtlcAddress, "Unlock", [4]byte{0xd3, 0x37, 0x91, 0xd3}, func() ([]byte, error) {
			return ptlcABI.EncodeFunction("Unlock", []interface{}{id, []byte{1}})
		}},
		{models.PtlcAddress, "ProxyUnlock", [4]byte{0x8b, 0xff, 0xc2, 0x16}, func() ([]byte, error) {
			return ptlcABI.EncodeFunction("ProxyUnlock", []interface{}{id, dest, []byte{1}})
		}},
		{models.PtlcAddress, "Reclaim", [4]byte{0x7e, 0x00, 0x3c, 0x8d}, func() ([]byte, error) {
			return ptlcABI.EncodeFunction("Reclaim", []interface{}{id})
		}},
		{models.PtlcAddress, "ReclaimWithSignature", [4]byte{0x98, 0x5e, 0x59, 0x4e}, func() ([]byte, error) {
			return ptlcABI.EncodeFunction("ReclaimWithSignature", []interface{}{id, []byte{1}})
		}},
		{models.PlasmaAddress, "SetVariables", [4]byte{0x15, 0xdb, 0x38, 0x94}, func() ([]byte, error) {
			return dynamicPlasmaABI.EncodeFunction("SetVariables", []interface{}{uint64(1), uint64(2), uint64(3), uint8(4), uint8(5)})
		}},
	}

	i := &Indexer{logger: zap.NewNop()}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			data, err := tt.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if got := [4]byte(data[:4]); got != tt.selector {
				t.Fatalf("selector = %x, want %x", got, tt.selector)
			}
			txData := i.tryDecodeTxData(&api.AccountBlock{AccountBlock: nom.AccountBlock{
				ToAddress: types.ParseAddressPanic(tt.contract),
				Data:      data,
			}})
			if txData == nil || txData.Method != tt.method {
				t.Fatalf("decoded %+v, want method %s", txData, tt.method)
			}
		})
	}
}
