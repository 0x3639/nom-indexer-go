package indexer

import (
	"strconv"

	"github.com/0x3639/znn-sdk-go/abi"
	"github.com/jackc/pgx/v5"
	"github.com/zenon-network/go-zenon/rpc/api"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// ABIs for go-zenon-v1 calls the SDK does not ship. They mirror
// internal/vm/contracts/{ptlc,plasma}/storage.go in go-zenon-v1.
var (
	ptlcABI = mustParseABI(`[
		{"type":"function","name":"Create","inputs":[{"name":"expirationTime","type":"int64"},{"name":"pointType","type":"uint8"},{"name":"pointLock","type":"bytes"},{"name":"destination","type":"address"}]},
		{"type":"function","name":"CreateWithReclaimLock","inputs":[{"name":"expirationTime","type":"int64"},{"name":"pointType","type":"uint8"},{"name":"pointLock","type":"bytes"},{"name":"destination","type":"address"},{"name":"reclaimPointType","type":"uint8"},{"name":"reclaimPointLock","type":"bytes"}]},
		{"type":"function","name":"Unlock","inputs":[{"name":"id","type":"hash"},{"name":"signature","type":"bytes"}]},
		{"type":"function","name":"ProxyUnlock","inputs":[{"name":"id","type":"hash"},{"name":"destination","type":"address"},{"name":"signature","type":"bytes"}]},
		{"type":"function","name":"Reclaim","inputs":[{"name":"id","type":"hash"}]},
		{"type":"function","name":"ReclaimWithSignature","inputs":[{"name":"id","type":"hash"},{"name":"signature","type":"bytes"}]}
	]`)

	// dynamicPlasmaABI is the Plasma method added by the Dynamic Plasma spork.
	dynamicPlasmaABI = mustParseABI(`[
		{"type":"function","name":"SetVariables","inputs":[{"name":"maxBasePlasmaInMomentum","type":"uint64"},{"name":"fusedPlasmaTarget","type":"uint64"},{"name":"powPlasmaTarget","type":"uint64"},{"name":"maxPriceChangePercent","type":"uint8"},{"name":"priceChangeDenominator","type":"uint8"}]}
	]`)
)

func mustParseABI(definition string) *abi.Abi {
	parsed, err := abi.FromJson(definition)
	if err != nil {
		panic("indexer: invalid built-in ABI: " + err.Error())
	}
	return parsed
}

// indexPtlcContract handles PTLC create, unlock and reclaim events. As with
// HTLCs, the entry id is the creating *send*-block hash, and settlements
// reference it.
func (i *Indexer) indexPtlcContract(batch *pgx.Batch, block *api.AccountBlock, txData *models.TxData, m *api.Momentum) {
	if block.PairedAccountBlock == nil {
		return
	}
	in := txData.Inputs
	height, ts := int64(m.Height), int64(m.TimestampUnix)

	switch txData.Method {
	case "Create", "CreateWithReclaimLock":
		paired := block.PairedAccountBlock
		id := paired.Hash.String()

		reclaimType := models.PtlcNoReclaimLock
		if txData.Method == "CreateWithReclaimLock" {
			reclaimType = int16(i.parsePtlcInt(id, "reclaimPointType", in["reclaimPointType"]))
		}
		i.repos.Ptlc.InsertBatch(batch, &models.Ptlc{
			ID:                 id,
			TimeLockedAddress:  paired.Address.String(),
			DestinationAddress: in["destination"],
			TokenStandard:      paired.TokenStandard.String(),
			Amount: safeBigIntToInt64(paired.Amount, i.logger,
				"ptlc amount overflow", zap.String("ptlcID", id)),
			ExpirationTimestamp: i.parsePtlcInt(id, "expirationTime", in["expirationTime"]),
			PointType:           int16(i.parsePtlcInt(id, "pointType", in["pointType"])),
			// Locks and signatures are ABI `bytes`: formatArg returns them as
			// raw byte strings, so they are always hex-encoded here.
			PointLock:                 bytesToHex([]byte(in["pointLock"])),
			ReclaimPointType:          reclaimType,
			ReclaimPointLock:          bytesToHex([]byte(in["reclaimPointLock"])),
			Status:                    int16(models.PtlcStatusActive),
			CreationMomentumHeight:    height,
			CreationMomentumTimestamp: ts,
		})

	case "Unlock", "ProxyUnlock":
		i.repos.Ptlc.SettleBatch(batch, in["id"], int16(models.PtlcStatusUnlocked),
			bytesToHex([]byte(in["signature"])), height, ts)

	case "Reclaim", "ReclaimWithSignature":
		i.repos.Ptlc.SettleBatch(batch, in["id"], int16(models.PtlcStatusReclaimed),
			bytesToHex([]byte(in["signature"])), height, ts)
	}
}

func (i *Indexer) parsePtlcInt(id, field, value string) int64 {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		i.logger.Warn("invalid ptlc input", zap.String("ptlcID", id),
			zap.String("field", field), zap.String("value", value), zap.Error(err))
	}
	return n
}
