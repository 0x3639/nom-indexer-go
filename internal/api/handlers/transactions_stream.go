package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/0x3639/nom-indexer-go/internal/api/dto"
	"github.com/0x3639/nom-indexer-go/internal/api/httpx"
	"github.com/0x3639/nom-indexer-go/internal/api/stream"
	"github.com/0x3639/nom-indexer-go/internal/auth"
	"github.com/0x3639/nom-indexer-go/internal/models"
)

// streamTxRepo is the slice of AccountBlockRepository the transactions
// stream handler needs for replay. Interface so handler tests can swap
// in a fake without Postgres.
type streamTxRepo interface {
	ListByMomentumHeightRange(
		ctx context.Context,
		fromMomentumHeight, toMomentumHeight int64,
		addressFilter string,
		limit int,
	) ([]*models.AccountBlock, error)
}

// TransactionsStream handles GET /api/v1/transactions/stream as a WebSocket.
//
// Auth (same as momentums/stream): Bearer header OR ?token= query
// param. Browsers can only use the query-param form.
//
// Query parameters:
//   - address (optional): when set, server filters frames to blocks
//     where address matches sender (address) OR recipient
//     (to_address). Without this, the stream is the full firehose of
//     every account_block the indexer commits.
//   - from_height (optional, int64): the MOMENTUM height at which to
//     start the replay. Catches up via a single range scan from that
//     momentum_height up to the chain tip (capped at streamReplayMaxRows)
//     before switching to live.
//
// Frames: one JSON object per account_block (matches dto.AccountBlock).
// Close codes mirror the momentums stream: 1000 normal, 1011 internal,
// 4000 slow_consumer.
//
//nolint:contextcheck // WS connection lifecycle is detached from r.Context by design — see body comment
func TransactionsStream(
	signer *auth.Signer,
	hub *stream.Hub[*dto.AccountBlock],
	txRepo streamTxRepo,
	momentumRepo streamMomentumsRepo,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. Auth — header preferred, query-param fallback for browsers.
		tok, codeStr := streamToken(r)
		if tok == "" {
			httpx.WriteProblem(w, http.StatusUnauthorized, codeStr,
				"missing JWT (Authorization header or ?token= query)")
			return
		}
		claims, err := signer.Verify(tok)
		if err != nil {
			httpx.WriteProblem(w, http.StatusUnauthorized, "invalid_token",
				"invalid token")
			return
		}
		subject := claims.Subject

		// 2. Parse optional query params.
		var fromMomentumHeight int64
		if v := r.URL.Query().Get("from_height"); v != "" {
			n, perr := strconv.ParseInt(v, 10, 64)
			if perr != nil || n < 0 {
				httpx.WriteProblem(w, http.StatusBadRequest, "invalid_from_height",
					"from_height must be a non-negative integer")
				return
			}
			fromMomentumHeight = n
		}
		addressFilter := r.URL.Query().Get("address")

		// 3. Load what the client is taken to have. This has to precede the
		// subscription: a replacement that was already stored when we look
		// must not have its event waiting in the subscription buffer.
		cursor := newStreamCursor(uint64(fromMomentumHeight))
		if err = cursor.loadBelowFloor(r.Context(), momentumRepo); err != nil {
			httpx.WriteProblem(w, http.StatusInternalServerError,
				"internal_error", "transactions stream could not read the starting height")
			return
		}

		// 4. Subscribe BEFORE upgrade so failures surface as plain HTTP.
		sub, err := hub.Subscribe(subject)
		if err != nil {
			switch {
			case errors.Is(err, stream.ErrHubNotRunning):
				httpx.WriteProblem(w, http.StatusServiceUnavailable,
					"stream_unavailable",
					"transactions stream is temporarily unavailable")
			case errors.Is(err, stream.ErrTooManyForSubject):
				httpx.WriteProblem(w, http.StatusTooManyRequests,
					"stream_subject_limit",
					"too many concurrent streams for this token's subject")
			default:
				httpx.WriteProblem(w, http.StatusInternalServerError,
					"internal_error", "stream subscribe failed")
			}
			return
		}
		defer sub.Close()

		// 5. Upgrade.
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := conn.CloseRead(context.Background())

		// 6. Optional replay + filter + live.
		if fromMomentumHeight > 0 {
			if err := replayTransactions(ctx, conn, txRepo, momentumRepo, fromMomentumHeight, addressFilter, cursor); err != nil {
				_ = conn.Close(websocket.StatusInternalError, "replay failed")
				return
			}
		}
		runTxLive(ctx, conn, sub, addressFilter, cursor)
	}
}

// replayTransactions issues a single range scan against account_blocks
// from fromMomentumHeight up to the indexer's tip (capped). Writes
// each row as a WS frame and records it in cursor, so the live loop can
// suppress only true replay duplicates without dropping other
// account_blocks from the same momentum.
func replayTransactions(
	ctx context.Context,
	conn *websocket.Conn,
	txRepo streamTxRepo,
	momentumRepo streamMomentumsRepo,
	fromMomentumHeight int64,
	addressFilter string,
	cursor *streamCursor,
) error {
	latest, err := momentumRepo.GetLatest(ctx)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	end := int64(latest.Height)
	if fromMomentumHeight > end {
		return nil
	}
	if end-fromMomentumHeight+1 > streamReplayMaxRows {
		end = fromMomentumHeight + streamReplayMaxRows - 1
	}

	rows, err := txRepo.ListByMomentumHeightRange(ctx, fromMomentumHeight, end, addressFilter, streamReplayMaxRows)
	if err != nil {
		return err
	}
	for _, ab := range rows {
		frame := dto.FromAccountBlock(ab)
		if err := writeTxFrame(ctx, conn, frame); err != nil {
			return err
		}
		cursor.markReplayed(uint64(frame.MomentumHeight), frame.MomentumHash, frame.Hash)
	}
	return nil
}

// runTxLive blocks on the subscriber channel + ping ticker, applying
// the optional per-address filter before each WS write. cursor
// suppresses replay duplicates without collapsing every account_block in
// the same momentum or hiding blocks re-announced after a reorganization.
func runTxLive(
	ctx context.Context,
	conn *websocket.Conn,
	sub *stream.Subscriber[*dto.AccountBlock],
	addressFilter string,
	cursor *streamCursor,
) {
	cursor.replayDone()
	pingTicker := time.NewTicker(streamPingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "server shutdown")
			return

		case ab, ok := <-sub.Recv():
			if !ok {
				_ = conn.Close(websocket.StatusInternalError, "hub closed")
				return
			}
			if sub.Lagged() > 0 {
				_ = conn.Close(4000, "slow_consumer: reconnect with from_height")
				return
			}
			if addressFilter != "" && ab.Address != addressFilter && ab.ToAddress != addressFilter {
				continue
			}
			if !cursor.accept(uint64(ab.MomentumHeight), ab.MomentumHash, ab.Hash) {
				continue
			}
			if err := writeTxFrame(ctx, conn, ab); err != nil {
				return
			}

		case <-pingTicker.C:
			pingCtx, cancel := context.WithTimeout(ctx, streamWriteTimeout)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

func writeTxFrame(ctx context.Context, conn *websocket.Conn, ab *dto.AccountBlock) error {
	body, err := json.Marshal(ab)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, streamWriteTimeout)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, body)
}
