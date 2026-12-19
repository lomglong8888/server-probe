// Package store 用 SQLite 持久化节点最新快照与历史采样。
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 实现的 SQLite 驱动

	"probe/internal/model"
)

// ErrNotFound 目标记录不存在。
var ErrNotFound = errors.New("记录不存在")

// ServerRecord 白名单中的一台服务器。
type ServerRecord struct {
	ID        string
	Name      string
	Key       string
	CreatedAt int64
}

// Admin 管理员账号。
type Admin struct {
	Username string
	PassHash string
}

// Record 一个节点的持久化数据。
type Record struct {
	Snap     model.Snapshot
	LastSeen time.Time
}

// Store 封装 SQLite 读写。
type Store struct {
	db          *sql.DB
	mu          sync.Mutex
	lastCompact map[string]int64 // 每个节点上次成功归档的时间，由 mu 保护
}

const schema = `
CREATE TABLE IF NOT EXISTS settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS servers (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  key        TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS admin_user (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  username   TEXT NOT NULL,
  pass_hash  TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS nodes (
  id        TEXT PRIMARY KEY,
  snapshot  TEXT NOT NULL,
  last_seen INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS samples (
  node_id TEXT NOT NULL,
  ts      INTEGER NOT NULL,
  cpu     REAL NOT NULL,
  mem     REAL NOT NULL,
  disk    REAL NOT NULL,
  rx      REAL NOT NULL,
  tx      REAL NOT NULL,
  temp    REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_samples_node_ts ON samples (node_id, ts DESC);
CREATE TABLE IF NOT EXISTS samples_hourly (
  node_id TEXT NOT NULL,
  hour INTEGER NOT NULL,
  n INTEGER NOT NULL,
  ts_sum INTEGER NOT NULL,
  cpu_sum REAL NOT NULL,
  mem_sum REAL NOT NULL,
  disk_sum REAL NOT NULL,
  rx_sum REAL NOT NULL,
  tx_sum REAL NOT NULL,
  temp_sum REAL NOT NULL,
  temp_n INTEGER NOT NULL,
  PRIMARY KEY (node_id, hour)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS traffic_daily (
  node_id TEXT NOT NULL,
  day     TEXT NOT NULL,
  rx      INTEGER NOT NULL,
  tx      INTEGER NOT NULL,
  PRIMARY KEY (node_id, day)
);
CREATE TABLE IF NOT EXISTS traffic_monthly (
  node_id TEXT NOT NULL,
  month   TEXT NOT NULL,
  rx      INTEGER NOT NULL,
  tx      INTEGER NOT NULL,
  PRIMARY KEY (node_id, month)
);
CREATE TABLE IF NOT EXISTS traffic_total (
  node_id TEXT PRIMARY KEY,
  rx      INTEGER NOT NULL,
  tx      INTEGER NOT NULL
);
`

const (
	// dailyRetentionDays 每日流量保留最近 30 天（含当天）。
	dailyRetentionDays = 30
	// monthlyRetentionMonths 每月流量保留最近 12 个月（含当月）。
	monthlyRetentionMonths = 12
)

// 从月初回推，避免 31 日落到没有 31 日的月份后溢出到下个月。
func monthStart(now time.Time, months int) string {
	return time.Date(now.Year(), now.Month()-time.Month(months-1), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
}

// trafficCutoffs 返回每日/每月流量的清理边界（早于边界的记录会被删除）。
func trafficCutoffs(now time.Time) (dailyCutoff, monthlyCutoff string) {
	return now.AddDate(0, 0, -(dailyRetentionDays - 1)).Format("2006-01-02"),
		monthStart(now, monthlyRetentionMonths)
}

// Open 打开（或创建）数据库并初始化表结构。
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// 单连接串行化写入，配合 WAL 避免 SQLITE_BUSY
	db.SetMaxOpenConns(1)

	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA busy_timeout = 5000",
		schema,
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("初始化数据库: %w", err)
		}
	}

	// 旧版 samples 表没有温度列，补上以支持温度历史曲线
	if err := ensureTempColumn(db); err != nil {
		db.Close()
		return nil, err
	}

	// 旧版只有 traffic_daily，启动时回填月度与累计表（仅补齐缺失记录）
	for _, stmt := range []string{
		`INSERT OR IGNORE INTO traffic_monthly (node_id, month, rx, tx)
		 SELECT node_id, substr(day, 1, 7), SUM(rx), SUM(tx) FROM traffic_daily
		  GROUP BY node_id, substr(day, 1, 7)`,
		`INSERT OR IGNORE INTO traffic_total (node_id, rx, tx)
		 SELECT node_id, SUM(rx), SUM(tx) FROM traffic_daily GROUP BY node_id`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("初始化流量统计: %w", err)
		}
	}

	now := time.Now()
	// 升级及重启时先汇总已有采样，再加载节点历史。
	store := &Store{db: db, lastCompact: make(map[string]int64)}
	if err := store.compactAll(now); err != nil {
		db.Close()
		return nil, fmt.Errorf("汇总历史采样: %w", err)
	}
	// 清理超期的每日 / 每月流量记录（累计表不清零）
	dailyCutoff, monthlyCutoff := trafficCutoffs(now)
	if _, err := db.Exec(`DELETE FROM traffic_daily WHERE day < ?`, dailyCutoff); err != nil {
		db.Close()
		return nil, fmt.Errorf("清理每日流量: %w", err)
	}
	if _, err := db.Exec(`DELETE FROM traffic_monthly WHERE month < ?`, monthlyCutoff); err != nil {
		db.Close()
		return nil, fmt.Errorf("清理每月流量: %w", err)
	}

	return store, nil
}

// ensureTempColumn 为旧数据库的 samples 表补充温度列，已存在时直接返回。
func ensureTempColumn(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(samples)`)
	if err != nil {
		return fmt.Errorf("检查采样表结构: %w", err)
	}
	found := false
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notNull   int
			dflt      any
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("检查采样表结构: %w", err)
		}
		if name == "temp" {
			found = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("检查采样表结构: %w", err)
	}
	if found {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE samples ADD COLUMN temp REAL NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("补充温度列: %w", err)
	}
	return nil
}

// Save 在同一事务中提交计数基准、采样、历史归档和流量增量。
func (s *Store) Save(snap model.Snapshot, p model.Point, parts []TrafficSlice) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO nodes (id, snapshot, last_seen) VALUES (?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET snapshot = excluded.snapshot, last_seen = excluded.last_seen`,
		snap.ID, string(raw), p.T,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(
		`INSERT INTO samples (node_id, ts, cpu, mem, disk, rx, tx, temp) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		snap.ID, p.T, p.CPU, p.Mem, p.Disk, p.Rx, p.Tx, p.Temp,
	); err != nil {
		return err
	}

	// 每次上报仍立即提交。过期样本按分钟批量归档，避免反复修改同一个小时桶。
	last, seen := s.lastCompact[snap.ID]
	compact := !seen || p.T < last || p.T-last >= 60
	if compact {
		if err := compactNode(tx, snap.ID, p.T); err != nil {
			return err
		}
	}
	if len(parts) > 0 {
		if err := addTraffic(tx, snap.ID, parts, time.Unix(p.T, 0)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if compact {
		s.lastCompact[snap.ID] = p.T
	}
	return nil
}

// LoadAll 仅恢复各节点的最新快照和上报时间。
func (s *Store) LoadAll() (map[string]*Record, error) {
	out := map[string]*Record{}

	rows, err := s.db.Query(`SELECT id, snapshot, last_seen FROM nodes`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, raw string
		var seen int64
		if err := rows.Scan(&id, &raw, &seen); err != nil {
			rows.Close()
			return nil, err
		}
		rec := &Record{LastSeen: time.Unix(seen, 0)}
		if err := json.Unmarshal([]byte(raw), &rec.Snap); err != nil {
			continue // 旧结构数据直接跳过，不影响其它节点
		}
		out[id] = rec
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// TrafficDaily 查询某节点最近 days 天的流量记录（按日期升序）。
func (s *Store) TrafficDaily(nodeID string, days int) ([]model.DailyTraffic, error) {
	if days <= 0 {
		days = 30
	}
	if days > 366 {
		days = 366
	}
	from := time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	rows, err := s.db.Query(
		`SELECT day, rx, tx FROM traffic_daily
		  WHERE node_id = ? AND day >= ? ORDER BY day`, nodeID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.DailyTraffic{}
	for rows.Next() {
		var d model.DailyTraffic
		var rx, tx int64
		if err := rows.Scan(&d.Day, &rx, &tx); err != nil {
			return nil, err
		}
		d.Rx, d.Tx = uint64(rx), uint64(tx)
		out = append(out, d)
	}
	return out, rows.Err()
}

// TrafficMonthly 按月汇总某节点最近 months 个月的流量（按月份升序，最多 12 个月）。
func (s *Store) TrafficMonthly(nodeID string, months int) ([]model.MonthlyTraffic, error) {
	if months <= 0 || months > monthlyRetentionMonths {
		months = monthlyRetentionMonths
	}
	from := monthStart(time.Now(), months)
	rows, err := s.db.Query(
		`SELECT month, rx, tx FROM traffic_monthly
		  WHERE node_id = ? AND month >= ? ORDER BY month`, nodeID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.MonthlyTraffic{}
	for rows.Next() {
		var m model.MonthlyTraffic
		var rx, tx int64
		if err := rows.Scan(&m.Month, &rx, &tx); err != nil {
			return nil, err
		}
		m.Rx, m.Tx = uint64(rx), uint64(tx)
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteNode 删除节点及其全部历史。
func (s *Store) DeleteNode(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM samples WHERE node_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM samples_hourly WHERE node_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM nodes WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// Close 关闭数据库。
func (s *Store) Close() error {
	return s.db.Close()
}

// CreateServer 添加一台白名单服务器。
func (s *Store) CreateServer(id, name, key string) error {
	_, err := s.db.Exec(
		`INSERT INTO servers (id, name, key, created_at) VALUES (?, ?, ?, ?)`,
		id, name, key, time.Now().Unix())
	return err
}

// DeleteServer 删除服务器及其监控数据。
func (s *Store) DeleteServer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, stmt := range []string{
		`DELETE FROM servers WHERE id = ?`,
		`DELETE FROM nodes WHERE id = ?`,
		`DELETE FROM samples WHERE node_id = ?`,
		`DELETE FROM samples_hourly WHERE node_id = ?`,
		`DELETE FROM traffic_daily WHERE node_id = ?`,
		`DELETE FROM traffic_monthly WHERE node_id = ?`,
		`DELETE FROM traffic_total WHERE node_id = ?`,
	} {
		if _, err := tx.Exec(stmt, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	delete(s.lastCompact, id)
	return nil
}

// RenameServer 修改指定节点的显示名称。
func (s *Store) RenameServer(id, name string) error {
	res, err := s.db.Exec(`UPDATE servers SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListServers 返回全部白名单服务器。
func (s *Store) ListServers() ([]ServerRecord, error) {
	rows, err := s.db.Query(`SELECT id, name, key, created_at FROM servers ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ServerRecord
	for rows.Next() {
		var r ServerRecord
		if err := rows.Scan(&r.ID, &r.Name, &r.Key, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetServer 按节点 ID 查询白名单记录。
func (s *Store) GetServer(id string) (*ServerRecord, error) {
	var r ServerRecord
	err := s.db.QueryRow(`SELECT id, name, key, created_at FROM servers WHERE id = ?`, id).
		Scan(&r.ID, &r.Name, &r.Key, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Admin 读取管理员账号，未初始化时返回 nil。
func (s *Store) Admin() (*Admin, error) {
	var a Admin
	err := s.db.QueryRow(`SELECT username, pass_hash FROM admin_user WHERE id = 1`).
		Scan(&a.Username, &a.PassHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// SaveAdmin 创建或覆盖管理员账号。
func (s *Store) SaveAdmin(username, passHash string) error {
	_, err := s.db.Exec(
		`INSERT INTO admin_user (id, username, pass_hash, updated_at) VALUES (1, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET username = excluded.username, pass_hash = excluded.pass_hash,
		 updated_at = excluded.updated_at`,
		username, passHash, time.Now().Unix())
	return err
}

// Setting 读取配置项，不存在时返回空字符串。
func (s *Store) Setting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SaveSetting 写入配置项。
func (s *Store) SaveSetting(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

// AveragesAll 统计每个白名单节点在 since（Unix 秒）之后的采样平均值（百分比）。
// 使用 (node_id, ts) 索引逐节点范围扫描，只关注仍在白名单中的节点。
func (s *Store) AveragesAll(since int64) (map[string]model.Averages, error) {
	rows, err := s.db.Query(
		`SELECT s.id, AVG(sm.cpu), AVG(sm.mem), AVG(sm.disk)
		   FROM servers s
		   JOIN samples sm ON sm.node_id = s.id AND sm.ts >= ?
		  GROUP BY s.id`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]model.Averages{}
	for rows.Next() {
		var id string
		var a model.Averages
		if err := rows.Scan(&id, &a.CPU, &a.Mem, &a.Disk); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// TrafficSlice 表示某一天的入/出流量增量（day 形如 2026-01-02）。
// 一次上报的增量可能跨越多个自然日，主控按时间占比拆成多条后一起写入。
type TrafficSlice struct {
	Day string
	Rx  uint64
	Tx  uint64
}

// addTraffic 由 Save 调用，与当前上报共用事务和时间边界。
func addTraffic(txDB *sql.Tx, nodeID string, parts []TrafficSlice, now time.Time) error {
	dailyCutoff, monthlyCutoff := trafficCutoffs(now)

	var totalRx, totalTx uint64
	for _, p := range parts {
		if p.Rx == 0 && p.Tx == 0 {
			continue
		}
		month := p.Day
		if len(month) > 7 {
			month = month[:7]
		}
		stmts := []struct {
			query string
			args  []any
		}{
			{`INSERT INTO traffic_daily (node_id, day, rx, tx) VALUES (?, ?, ?, ?)
			   ON CONFLICT(node_id, day) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx`,
				[]any{nodeID, p.Day, int64(p.Rx), int64(p.Tx)}},
			{`INSERT INTO traffic_monthly (node_id, month, rx, tx) VALUES (?, ?, ?, ?)
			   ON CONFLICT(node_id, month) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx`,
				[]any{nodeID, month, int64(p.Rx), int64(p.Tx)}},
		}
		for _, st := range stmts {
			if _, err := txDB.Exec(st.query, st.args...); err != nil {
				return err
			}
		}
		totalRx += p.Rx
		totalTx += p.Tx
	}

	if totalRx > 0 || totalTx > 0 {
		if _, err := txDB.Exec(
			`INSERT INTO traffic_total (node_id, rx, tx) VALUES (?, ?, ?)
			   ON CONFLICT(node_id) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx`,
			nodeID, int64(totalRx), int64(totalTx)); err != nil {
			return err
		}
	}

	for _, st := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM traffic_daily WHERE node_id = ? AND day < ?`, []any{nodeID, dailyCutoff}},
		{`DELETE FROM traffic_monthly WHERE node_id = ? AND month < ?`, []any{nodeID, monthlyCutoff}},
	} {
		if _, err := txDB.Exec(st.query, st.args...); err != nil {
			return err
		}
	}
	return nil
}

// 日、月、累计表均可按主键查找。一次查询读取同一份数据库快照。
const trafficQuery = `SELECT s.id, COALESCE(d.rx,0), COALESCE(d.tx,0),
       COALESCE(m.rx,0), COALESCE(m.tx,0), COALESCE(t.rx,0), COALESCE(t.tx,0)
  FROM servers s
  LEFT JOIN traffic_daily d ON d.node_id=s.id AND d.day=?
  LEFT JOIN traffic_monthly m ON m.node_id=s.id AND m.month=?
  LEFT JOIN traffic_total t ON t.node_id=s.id`

func scanTraffic(row interface{ Scan(...any) error }) (string, model.Traffic, error) {
	var id string
	var t model.Traffic
	err := row.Scan(&id, &t.RxToday, &t.TxToday, &t.RxMonth, &t.TxMonth, &t.RxTotal, &t.TxTotal)
	return id, t, err
}

func (s *Store) TrafficForNode(id string, now time.Time) (model.Traffic, error) {
	_, t, err := scanTraffic(s.db.QueryRow(trafficQuery+" WHERE s.id=?",
		now.Format("2006-01-02"), now.Format("2006-01"), id))
	return t, err
}

func (s *Store) TrafficAll(today, month string) (map[string]model.Traffic, error) {
	rows, err := s.db.Query(trafficQuery, today, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]model.Traffic)
	for rows.Next() {
		id, t, err := scanTraffic(rows)
		if err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}
