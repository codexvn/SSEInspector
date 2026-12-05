// Package queue 实现客户端待同步事件的 SQLCipher 持久化队列。
package queue

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

// Queue 持有一个数据库连接，关闭后不能继续使用。
type Queue struct {
	db             *sql.DB
	path           string
	epoch          string
	keyFingerprint [sha256.Size]byte
}

// Event 保存待上报的原始事件，序号由本地事务分配。
type Event struct {
	RequestID string
	Sequence  int64
	EventID   string
	Kind      string
	Metadata  string
	Payload   []byte
	SHA256    string
}

// Stats 区分尚未完成的请求数、待确认事件数和事件正文的逻辑字节数。
type Stats struct {
	Requests     int64
	Events       int64
	PayloadBytes int64
}

// checkCipher 在接触队列文件前确认链接的是 SQLCipher，而非普通 SQLite。
func checkCipher(ctx context.Context) error {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return errors.New("无法初始化数据库驱动")
	}
	defer db.Close()
	var version string
	if err := db.QueryRowContext(ctx, "PRAGMA cipher_version").Scan(&version); err != nil || version == "" {
		return errors.New("未检测到 SQLCipher，拒绝打开队列")
	}
	return nil
}

// Open 使用原始 32 字节密钥打开队列；仅显式允许时创建新文件。
func Open(ctx context.Context, path string, key []byte, create bool) (*Queue, error) {
	if len(key) != 32 {
		return nil, errors.New("队列密钥长度无效")
	}
	if err := checkCipher(ctx); err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("队列路径无效: %w", err)
	}
	if create {
		file, err := os.OpenFile(absolute, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, fmt.Errorf("创建队列文件失败: %w", err)
		}
		if err = file.Close(); err != nil {
			return nil, fmt.Errorf("关闭新队列文件失败: %w", err)
		}
	} else if info, err := os.Stat(absolute); err != nil {
		return nil, fmt.Errorf("队列文件不可用: %w", err)
	} else if !info.Mode().IsRegular() {
		return nil, errors.New("队列路径不是普通文件")
	}

	// SQLCipher 的 URI 密钥在 SQLite 连接初始化时生效，早于驱动执行其他 PRAGMA。
	slashPath := filepath.ToSlash(absolute)
	if filepath.VolumeName(absolute) != "" && !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{Scheme: "file", Path: slashPath}
	query := url.Values{}
	query.Set("hexkey", hex.EncodeToString(key))
	query.Set("_foreign_keys", "on")
	u.RawQuery = query.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, errors.New("创建队列数据库连接失败")
	}
	db.SetMaxOpenConns(1)
	q := &Queue{db: db, path: absolute, keyFingerprint: sha256.Sum256(key)}
	if err = q.initialize(ctx, create); err != nil {
		db.Close()
		// 驱动错误可能包含连接字符串，不能泄露 URI 中的密钥。
		return nil, errors.New("无法解密或初始化队列数据库")
	}
	return q, nil
}

func (q *Queue) initialize(ctx context.Context, create bool) error {
	var journalMode string
	if err := q.db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
		return err
	}
	if !strings.EqualFold(journalMode, "wal") {
		return errors.New("队列数据库不能启用 WAL")
	}
	for _, statement := range []string{"PRAGMA synchronous = FULL", "PRAGMA temp_store = MEMORY"} {
		if _, err := q.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if !create {
		var version int
		if err := q.db.QueryRowContext(ctx, "SELECT version, epoch FROM queue_identity WHERE id = 1").
			Scan(&version, &q.epoch); err != nil {
			return err
		}
		if version != 1 || q.epoch == "" {
			return errors.New("队列身份或版本无效")
		}
		// 运行中请求可以先持久化、后决定上报方式；老队列中原有事件保持可发送。
		_, err := q.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS queue_upload_holds (
			request_id TEXT PRIMARY KEY REFERENCES queue_requests(request_id) ON DELETE CASCADE
		)`)
		if err != nil {
			return err
		}
		return nil
	}
	var epoch [16]byte
	if _, err := rand.Read(epoch[:]); err != nil {
		return fmt.Errorf("生成队列世代失败: %w", err)
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`CREATE TABLE queue_identity (
			id INTEGER PRIMARY KEY CHECK (id = 1), version INTEGER NOT NULL, epoch TEXT NOT NULL
		)`,
		`CREATE TABLE queue_requests (
			request_id TEXT PRIMARY KEY, next_sequence INTEGER NOT NULL DEFAULT 0,
			acked_through INTEGER NOT NULL DEFAULT -1, finished INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE queue_events (
			request_id TEXT NOT NULL, sequence INTEGER NOT NULL, event_id TEXT NOT NULL,
			kind TEXT NOT NULL, metadata TEXT NOT NULL, payload BLOB NOT NULL,
			payload_sha256 TEXT NOT NULL, PRIMARY KEY (request_id, sequence),
			FOREIGN KEY (request_id) REFERENCES queue_requests(request_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE queue_retired (request_id TEXT PRIMARY KEY)`,
		`CREATE TABLE queue_upload_holds (
			request_id TEXT PRIMARY KEY REFERENCES queue_requests(request_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE credential_nonces (nonce BLOB PRIMARY KEY NOT NULL)`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	q.epoch = hex.EncodeToString(epoch[:])
	if _, err := tx.ExecContext(ctx, "INSERT INTO queue_identity (id, version, epoch) VALUES (1, 1, ?)", q.epoch); err != nil {
		return err
	}
	return tx.Commit()
}

// Epoch 在重启后保持不变，重建队列时重新生成。
func (q *Queue) Epoch() string { return q.epoch }

// Close 把 WAL 合并进主库后释放连接，缩短下次重开时的恢复路径。
// Windows 上句柄可能在返回后短暂占用；并发测试清理临时目录时的偶发失败属于测试环境问题。
func (q *Queue) Close() error {
	if _, err := q.db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		_ = q.db.Close()
		return fmt.Errorf("队列检查点失败: %w", err)
	}
	return q.db.Close()
}

// Stats 在同一查询中读取队列概况；字节数不包含数据库文件和 WAL 的开销。
func (q *Queue) Stats(ctx context.Context) (Stats, error) {
	var stats Stats
	err := q.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM queue_requests),
		COUNT(*), COALESCE(SUM(length(payload)), 0) FROM queue_events`).
		Scan(&stats.Requests, &stats.Events, &stats.PayloadBytes)
	if err != nil {
		return Stats{}, fmt.Errorf("读取同步队列状态失败: %w", err)
	}
	return stats, nil
}

// ReserveCredentialNonce 在加密前持久化随机数，失败或中断时也不能再次使用该值。
// 队列与凭据必须属于同一主密钥；旧队列若没有随机数记录则拒绝加密。
func (q *Queue) ReserveCredentialNonce(ctx context.Context, key []byte) ([]byte, error) {
	if q == nil || len(key) != 32 {
		return nil, errors.New("凭据加密队列或密钥无效")
	}
	fingerprint := sha256.Sum256(key)
	if subtle.ConstantTimeCompare(fingerprint[:], q.keyFingerprint[:]) != 1 {
		return nil, errors.New("凭据主密钥与队列密钥不匹配")
	}
	for {
		nonce := make([]byte, 12)
		if _, err := rand.Read(nonce); err != nil {
			return nil, fmt.Errorf("生成凭据随机数失败: %w", err)
		}
		result, err := q.db.ExecContext(ctx, "INSERT OR IGNORE INTO credential_nonces (nonce) VALUES (?)", nonce)
		if err != nil {
			return nil, fmt.Errorf("无法持久化凭据随机数: %w", err)
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("无法确认凭据随机数: %w", err)
		}
		if inserted == 1 {
			return nonce, nil
		}
	}
}

// Append 在同一个事务中分配序号并保存载荷；成功后事件已经持久化。
func (q *Queue) Append(ctx context.Context, requestID, kind, metadata string, payload []byte) (Event, error) {
	return q.append(ctx, requestID, kind, metadata, payload, false)
}

// AppendHeld 将首个事件和上报暂缓状态写入同一事务，避免同步任务抢先发送。
func (q *Queue) AppendHeld(ctx context.Context, requestID, kind, metadata string, payload []byte) (Event, error) {
	return q.append(ctx, requestID, kind, metadata, payload, true)
}

func (q *Queue) append(ctx context.Context, requestID, kind, metadata string, payload []byte, hold bool) (Event, error) {
	if requestID == "" || kind == "" || !json.Valid([]byte(metadata)) || !strings.HasPrefix(strings.TrimSpace(metadata), "{") {
		return Event{}, errors.New("待同步事件格式无效")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Event{}, fmt.Errorf("生成事件标识失败: %w", err)
	}
	ownedPayload := make([]byte, len(payload))
	copy(ownedPayload, payload)
	digest := sha256.Sum256(ownedPayload)
	event := Event{
		RequestID: requestID, EventID: hex.EncodeToString(id[:]), Kind: kind,
		Metadata: metadata, Payload: ownedPayload, SHA256: hex.EncodeToString(digest[:]),
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, fmt.Errorf("开始队列事务失败: %w", err)
	}
	defer tx.Rollback()
	var retired bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM queue_retired WHERE request_id = ?)", requestID).
		Scan(&retired); err != nil {
		return Event{}, fmt.Errorf("检查队列请求状态失败: %w", err)
	}
	if retired {
		return Event{}, errors.New("不能重复使用已完成的请求标识")
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO queue_requests (request_id) VALUES (?)", requestID); err != nil {
		return Event{}, fmt.Errorf("创建队列请求失败: %w", err)
	}
	var finished bool
	if err = tx.QueryRowContext(ctx, "SELECT next_sequence, finished FROM queue_requests WHERE request_id = ?", requestID).
		Scan(&event.Sequence, &finished); err != nil {
		return Event{}, fmt.Errorf("读取队列序号失败: %w", err)
	}
	if finished {
		return Event{}, errors.New("已完成的队列请求不能追加事件")
	}
	if hold {
		if event.Sequence != 0 {
			return Event{}, errors.New("只能暂缓尚未开始的请求")
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO queue_upload_holds (request_id) VALUES (?)", requestID); err != nil {
			return Event{}, fmt.Errorf("暂缓队列请求失败: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO queue_events
		(request_id, sequence, event_id, kind, metadata, payload, payload_sha256) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		event.RequestID, event.Sequence, event.EventID, event.Kind, event.Metadata, event.Payload, event.SHA256); err != nil {
		return Event{}, fmt.Errorf("保存队列事件失败: %w", err)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE queue_requests SET next_sequence = next_sequence + 1 WHERE request_id = ?", requestID); err != nil {
		return Event{}, fmt.Errorf("更新队列序号失败: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return Event{}, fmt.Errorf("提交队列事件失败: %w", err)
	}
	return event, nil
}

// Next 按入队顺序返回事件，防止持续写入的请求长期阻塞其他请求。
// 读取完成后立即释放连接，不在发送期间持有数据库锁。
func (q *Queue) Next(ctx context.Context) (Event, error) {
	var event Event
	err := q.db.QueryRowContext(ctx, `SELECT e.request_id, e.sequence, e.event_id, e.kind, e.metadata, e.payload, e.payload_sha256
		FROM queue_events e WHERE NOT EXISTS (SELECT 1 FROM queue_upload_holds h WHERE h.request_id = e.request_id) ORDER BY e.rowid LIMIT 1`).
		Scan(&event.RequestID, &event.Sequence, &event.EventID, &event.Kind, &event.Metadata, &event.Payload, &event.SHA256)
	return event, err
}

// NextExcluding 跳过暂不可处理的请求，同时保留同一请求的事件顺序。
func (q *Queue) NextExcluding(ctx context.Context, excluded map[string]struct{}) (Event, error) {
	if len(excluded) == 0 {
		return q.Next(ctx)
	}
	rows, err := q.db.QueryContext(ctx, `SELECT e.request_id, e.sequence FROM queue_events e
		WHERE NOT EXISTS (SELECT 1 FROM queue_upload_holds h WHERE h.request_id = e.request_id) ORDER BY e.rowid`)
	if err != nil {
		return Event{}, err
	}
	var requestID string
	var sequence int64
	var found bool
	for rows.Next() {
		if err = rows.Scan(&requestID, &sequence); err != nil {
			break
		}
		if _, blocked := excluded[requestID]; !blocked {
			found = true
			break
		}
	}
	if err == nil {
		err = rows.Err()
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Event{}, err
	}
	if !found {
		return Event{}, sql.ErrNoRows
	}
	var event Event
	err = q.db.QueryRowContext(ctx, `SELECT request_id, sequence, event_id, kind, metadata, payload, payload_sha256
		FROM queue_events WHERE request_id = ? AND sequence = ?`, requestID, sequence).
		Scan(&event.RequestID, &event.Sequence, &event.EventID, &event.Kind, &event.Metadata, &event.Payload, &event.SHA256)
	return event, err
}

// ReleaseHeld 允许已确认需要完整上报的请求参与同步；事件内容和顺序保持不变。
func (q *Queue) ReleaseHeld(ctx context.Context, requestID string) error {
	result, err := q.db.ExecContext(ctx, "DELETE FROM queue_upload_holds WHERE request_id = ?", requestID)
	if err != nil {
		return fmt.Errorf("恢复队列请求上报失败: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取队列暂缓状态失败: %w", err)
	}
	if count != 1 {
		return errors.New("队列请求没有处于暂缓状态")
	}
	return nil
}

// CompleteHeldMetrics 将尚未发送的完整暂存记录原子替换为链路指标，并同时结束请求。
// 调用方只能在确认下游已经负责完整记录后使用；失败时事务回滚并保留原始事件。
func (q *Queue) CompleteHeldMetrics(ctx context.Context, requestID, startMetadata, metricsMetadata string) error {
	for _, metadata := range []string{startMetadata, metricsMetadata} {
		if !json.Valid([]byte(metadata)) || !strings.HasPrefix(strings.TrimSpace(metadata), "{") {
			return errors.New("链路指标元数据无效")
		}
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始队列指标转换事务失败: %w", err)
	}
	defer tx.Rollback()
	var nextSequence, acknowledged int64
	var finished bool
	err = tx.QueryRowContext(ctx, `SELECT r.next_sequence, r.acked_through, r.finished
		FROM queue_requests r JOIN queue_upload_holds h ON h.request_id = r.request_id WHERE r.request_id = ?`, requestID).
		Scan(&nextSequence, &acknowledged, &finished)
	if err != nil {
		return fmt.Errorf("读取暂缓请求失败: %w", err)
	}
	if finished || nextSequence == 0 || acknowledged != -1 {
		return errors.New("暂缓请求不能转换为链路指标")
	}
	var firstKind string
	if err = tx.QueryRowContext(ctx, "SELECT kind FROM queue_events WHERE request_id = ? AND sequence = 0", requestID).Scan(&firstKind); err != nil || firstKind != "request.started" {
		return errors.New("暂缓请求缺少开始事件")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM queue_events WHERE request_id = ?", requestID); err != nil {
		return fmt.Errorf("替换暂缓请求失败: %w", err)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE queue_requests SET next_sequence = 0 WHERE request_id = ?", requestID); err != nil {
		return fmt.Errorf("重置暂缓请求序号失败: %w", err)
	}
	sequence := int64(0)
	if err = appendRecoveryEvent(ctx, tx, requestID, &sequence, "request.started", startMetadata); err != nil {
		return err
	}
	if err = appendRecoveryEvent(ctx, tx, requestID, &sequence, "metrics.completed", metricsMetadata); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE queue_requests SET finished = 1 WHERE request_id = ?", requestID); err != nil {
		return fmt.Errorf("结束链路指标请求失败: %w", err)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM queue_upload_holds WHERE request_id = ?", requestID); err != nil {
		return fmt.Errorf("恢复链路指标上报失败: %w", err)
	}
	return tx.Commit()
}

// RecoverUnfinished 为进程异常退出时仍标记未完成的请求补写终态。
// 已完成响应只需补写缺失指标；其余请求明确标记采集不完整，不能伪装成完整记录。
func (q *Queue) RecoverUnfinished(ctx context.Context) (int, error) {
	rows, err := q.db.QueryContext(ctx, "SELECT request_id FROM queue_requests WHERE finished = 0 ORDER BY rowid")
	if err != nil {
		return 0, fmt.Errorf("读取未完成队列请求失败: %w", err)
	}
	var requestIDs []string
	for rows.Next() {
		var requestID string
		if err = rows.Scan(&requestID); err != nil {
			break
		}
		requestIDs = append(requestIDs, requestID)
	}
	if err == nil {
		err = rows.Err()
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, fmt.Errorf("读取未完成队列请求失败: %w", err)
	}
	for _, requestID := range requestIDs {
		if err := q.recoverUnfinishedRequest(ctx, requestID); err != nil {
			return 0, err
		}
	}
	// 异常退出时无法确认下游的处理结果：恢复完整记录，宁可重复也不丢数据。
	if _, err := q.db.ExecContext(ctx, "DELETE FROM queue_upload_holds"); err != nil {
		return 0, fmt.Errorf("恢复暂缓上报的请求失败: %w", err)
	}
	return len(requestIDs), nil
}

func (q *Queue) recoverUnfinishedRequest(ctx context.Context, requestID string) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始队列恢复事务失败: %w", err)
	}
	defer tx.Rollback()
	var nextSequence int64
	if err = tx.QueryRowContext(ctx, "SELECT next_sequence FROM queue_requests WHERE request_id = ? AND finished = 0", requestID).
		Scan(&nextSequence); err != nil {
		return fmt.Errorf("读取队列恢复位置失败: %w", err)
	}
	hasEvent := func(kind string) (bool, error) {
		var present bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM queue_events WHERE request_id = ? AND kind = ?)", requestID, kind).Scan(&present)
		return present, err
	}
	responseCompleted, err := hasEvent("response.completed")
	if err != nil {
		return fmt.Errorf("读取队列终态失败: %w", err)
	}
	failed, err := hasEvent("request.failed")
	if err != nil {
		return fmt.Errorf("读取队列失败状态失败: %w", err)
	}
	incomplete, err := hasEvent("capture.incomplete")
	if err != nil {
		return fmt.Errorf("读取队列不完整状态失败: %w", err)
	}
	metrics, err := hasEvent("metrics.completed")
	if err != nil {
		return fmt.Errorf("读取队列指标状态失败: %w", err)
	}
	if !metrics {
		if !responseCompleted && !failed && !incomplete {
			if err = appendRecoveryEvent(ctx, tx, requestID, &nextSequence, "capture.incomplete", `{"reason":"client_restart"}`); err != nil {
				return err
			}
		}
		if err = appendRecoveryEvent(ctx, tx, requestID, &nextSequence, "metrics.completed", `{"total_ns":0,"recovered_after_restart":true}`); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE queue_requests SET finished = 1 WHERE request_id = ?", requestID); err != nil {
		return fmt.Errorf("保存队列恢复终态失败: %w", err)
	}
	return tx.Commit()
}

func appendRecoveryEvent(ctx context.Context, tx *sql.Tx, requestID string, sequence *int64, kind, metadata string) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return fmt.Errorf("生成恢复事件标识失败: %w", err)
	}
	payload := []byte{}
	digest := sha256.Sum256(payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO queue_events
		(request_id, sequence, event_id, kind, metadata, payload, payload_sha256) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		requestID, *sequence, hex.EncodeToString(id[:]), kind, metadata, payload, hex.EncodeToString(digest[:])); err != nil {
		return fmt.Errorf("保存恢复事件失败: %w", err)
	}
	*sequence++
	if _, err := tx.ExecContext(ctx, "UPDATE queue_requests SET next_sequence = ? WHERE request_id = ?", *sequence, requestID); err != nil {
		return fmt.Errorf("更新恢复事件序号失败: %w", err)
	}
	return nil
}

// Acknowledge 删除服务端连续确认的事件；不能越过本地已经提交的序号。
func (q *Queue) Acknowledge(ctx context.Context, requestID string, through int64) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始确认事务失败: %w", err)
	}
	defer tx.Rollback()
	var next, previous int64
	var finished bool
	if err = tx.QueryRowContext(ctx, "SELECT next_sequence, acked_through, finished FROM queue_requests WHERE request_id = ?", requestID).
		Scan(&next, &previous, &finished); err != nil {
		return fmt.Errorf("读取确认位置失败: %w", err)
	}
	if through < -1 || through >= next {
		return errors.New("确认位置超出已持久化事件")
	}
	if through <= previous {
		return tx.Commit()
	}
	// 每次上传只校验一个事件，不能借连续确认位置跳过未验证的本地事件。
	if through != previous+1 {
		return errors.New("确认位置不能跳过未验证的事件")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM queue_events WHERE request_id = ? AND sequence <= ?", requestID, through); err != nil {
		return fmt.Errorf("清理已确认事件失败: %w", err)
	}
	if finished && through == next-1 {
		if _, err = tx.ExecContext(ctx, "INSERT INTO queue_retired (request_id) VALUES (?)", requestID); err != nil {
			return fmt.Errorf("保存已完成请求标识失败: %w", err)
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM queue_requests WHERE request_id = ?", requestID)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE queue_requests SET acked_through = ? WHERE request_id = ?", through, requestID)
	}
	if err != nil {
		return fmt.Errorf("保存确认位置失败: %w", err)
	}
	return tx.Commit()
}

// Finish 标记事件写入结束；全部事件确认后删除请求状态。
func (q *Queue) Finish(ctx context.Context, requestID string) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始完成事务失败: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE queue_requests SET finished = 1 WHERE request_id = ?", requestID)
	if err != nil {
		return fmt.Errorf("更新队列请求状态失败: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取状态更新结果失败: %w", err)
	}
	if n == 0 {
		return errors.New("队列请求不存在")
	}
	var next, acked int64
	if err = tx.QueryRowContext(ctx, "SELECT next_sequence, acked_through FROM queue_requests WHERE request_id = ?", requestID).
		Scan(&next, &acked); err != nil {
		return fmt.Errorf("读取队列请求状态失败: %w", err)
	}
	if acked == next-1 {
		if _, err = tx.ExecContext(ctx, "INSERT INTO queue_retired (request_id) VALUES (?)", requestID); err != nil {
			return fmt.Errorf("保存已完成请求标识失败: %w", err)
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM queue_requests WHERE request_id = ?", requestID)
	}
	if err != nil {
		return fmt.Errorf("清理已确认请求失败: %w", err)
	}
	return tx.Commit()
}
