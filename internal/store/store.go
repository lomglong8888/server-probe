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
	History  []model.Point
}

// Store 封装 SQLite 读写。
type Store struct {
	db        *sql.DB
	retention time.Duration // 历史采样在数据库中的保留时长
	mu        sync.Mutex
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

// trafficCutoffs 返回每日/每月流量的清理边界（早于边界的记录会被删除）。
func trafficCutoffs(now time.Time) (dailyCutoff, monthlyCutoff string) {
	return now.AddDate(0, 0, -(dailyRetentionDays - 1)).Format("2006-01-02"),
		now.AddDate(0, -(monthlyRetentionMonths - 1), 0).Format("2006-01")
}

// Open 打开（或创建）数据库并初始化表结构。
// retention 为历史采样在数据库中的保留时长，超期采样会被清理。
func Open(path string, retention time.Duration) (*Store, error) {
	if retention <= 0 {
		retention = 7 * 24 * time.Hour
	}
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
	// 启动时清理超过保留期的历史采样
	cutoff := now.Add(-retention).Unix()
	if _, err := db.Exec(`DELETE FROM samples WHERE ts < ?`, cutoff); err != nil {
		db.Close()
		return nil, fmt.Errorf("清理历史采样: %w", err)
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

	return &Store{db: db, retention: retention}, nil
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

// Save 写入节点最新快照与一个采样点，并按保留时长清理过期历史。
func (s *Store) Save(snap model.Snapshot, p model.Point) error {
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

	// 按保留时长裁剪：超过 retention 的采样直接删除
	cutoff := p.T - int64(s.retention.Seconds())
	if _, err := tx.Exec(
		`DELETE FROM samples WHERE node_id = ? AND ts < ?`, snap.ID, cutoff,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// LoadAll 读取全部节点的最新快照，并加载每个节点最近 limit 个采样点到内存。
func (s *Store) LoadAll(limit int) (map[string]*Record, error) {
	if limit <= 0 {
		limit = 720
	}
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

	for id, rec := range out {
		hrows, err := s.db.Query(
			`SELECT ts, cpu, mem, disk, rx, tx, temp FROM (
			   SELECT ts, cpu, mem, disk, rx, tx, temp FROM samples
			    WHERE node_id = ? ORDER BY ts DESC LIMIT ?
			 ) ORDER BY ts ASC`, id, limit)
		if err != nil {
			return nil, err
		}
		for hrows.Next() {
			var p model.Point
			if err := hrows.Scan(&p.T, &p.CPU, &p.Mem, &p.Disk, &p.Rx, &p.Tx, &p.Temp); err != nil {
				hrows.Close()
				return nil, err
			}
			rec.History = append(rec.History, p)
		}
		if err := hrows.Err(); err != nil {
			hrows.Close()
			return nil, err
		}
		hrows.Close()
	}
	return out, nil
}

// History 按时间范围查询历史采样，并在点数超过 maxPoints 时按桶取平均降采样。
func (s *Store) History(nodeID string, from, to int64, maxPoints int) ([]model.Point, error) {
	if maxPoints <= 0 {
		maxPoints = 480
	}
	if to <= from {
		return nil, nil
	}
	// 桶宽按整秒取整，至少 1 秒；用绝对时间戳整除分桶
	bucket := (to - from) / int64(maxPoints)
	if bucket < 1 {
		bucket = 1
	}

	rows, err := s.db.Query(
		`SELECT CAST(AVG(ts) AS INTEGER), AVG(cpu), AVG(mem), AVG(disk), AVG(rx), AVG(tx), AVG(temp)
		   FROM samples
		  WHERE node_id = ? AND ts >= ? AND ts <= ?
		  GROUP BY ts / ?
		  ORDER BY 1`, nodeID, from, to, bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.Point{}
	for rows.Next() {
		var p model.Point
		if err := rows.Scan(&p.T, &p.CPU, &p.Mem, &p.Disk, &p.Rx, &p.Tx, &p.Temp); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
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
	if months <= 0 {
		months = 12
	}
	if months > 12 {
		months = 12
	}
	from := time.Now().AddDate(0, -(months - 1), 0).Format("2006-01")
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
		`DELETE FROM traffic_daily WHERE node_id = ?`,
		`DELETE FROM traffic_monthly WHERE node_id = ?`,
		`DELETE FROM traffic_total WHERE node_id = ?`,
	} {
		if _, err := tx.Exec(stmt, id); err != nil {
			return err
		}
	}
	return tx.Commit()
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
		`SELECT sm.node_id, AVG(sm.cpu), AVG(sm.mem), AVG(sm.disk)
		   FROM servers s
		   JOIN samples sm ON sm.node_id = s.id AND sm.ts >= ?
		  GROUP BY sm.node_id`, since)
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

// AddTraffic 累加某节点某天的入/出流量，同时维护月表与永不清零的累计表，
// 并清理超过保留期的每日（30 天）/ 每月（12 个月）记录。
func (s *Store) AddTraffic(nodeID, day string, rx, tx uint64) error {
	month := day
	if len(month) > 7 {
		month = month[:7]
	}
	dailyCutoff, monthlyCutoff := trafficCutoffs(time.Now())

	s.mu.Lock()
	defer s.mu.Unlock()

	txDB, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer txDB.Rollback()

	stmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO traffic_daily (node_id, day, rx, tx) VALUES (?, ?, ?, ?)
		   ON CONFLICT(node_id, day) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx`,
			[]any{nodeID, day, int64(rx), int64(tx)}},
		{`INSERT INTO traffic_monthly (node_id, month, rx, tx) VALUES (?, ?, ?, ?)
		   ON CONFLICT(node_id, month) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx`,
			[]any{nodeID, month, int64(rx), int64(tx)}},
		{`INSERT INTO traffic_total (node_id, rx, tx) VALUES (?, ?, ?)
		   ON CONFLICT(node_id) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx`,
			[]any{nodeID, int64(rx), int64(tx)}},
		{`DELETE FROM traffic_daily WHERE node_id = ? AND day < ?`,
			[]any{nodeID, dailyCutoff}},
		{`DELETE FROM traffic_monthly WHERE node_id = ? AND month < ?`,
			[]any{nodeID, monthlyCutoff}},
	}
	for _, st := range stmts {
		if _, err := txDB.Exec(st.query, st.args...); err != nil {
			return err
		}
	}
	return txDB.Commit()
}

// TrafficAll 按节点汇总今日/本月/累计流量，today 形如 2026-12-17，month 形如 2026-12。
// 今日取自 traffic_daily，本月取自 traffic_monthly，累计取自永不清零的 traffic_total。
func (s *Store) TrafficAll(today, month string) (map[string]model.Traffic, error) {
	tmp := map[string]*model.Traffic{}
	get := func(id string) *model.Traffic {
		t, ok := tmp[id]
		if !ok {
			t = &model.Traffic{}
			tmp[id] = t
		}
		return t
	}

	if err := s.collectTraffic(
		`SELECT node_id, rx, tx FROM traffic_daily WHERE day = ?`, []any{today},
		func(id string, rx, tx uint64) {
			t := get(id)
			t.RxToday, t.TxToday = rx, tx
		}); err != nil {
		return nil, err
	}
	if err := s.collectTraffic(
		`SELECT node_id, rx, tx FROM traffic_monthly WHERE month = ?`, []any{month},
		func(id string, rx, tx uint64) {
			t := get(id)
			t.RxMonth, t.TxMonth = rx, tx
		}); err != nil {
		return nil, err
	}
	if err := s.collectTraffic(
		`SELECT node_id, rx, tx FROM traffic_total`, nil,
		func(id string, rx, tx uint64) {
			t := get(id)
			t.RxTotal, t.TxTotal = rx, tx
		}); err != nil {
		return nil, err
	}

	out := make(map[string]model.Traffic, len(tmp))
	for id, t := range tmp {
		out[id] = *t
	}
	return out, nil
}

func (s *Store) collectTraffic(query string, args []any, fn func(id string, rx, tx uint64)) error {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var rx, tx int64
		if err := rows.Scan(&id, &rx, &tx); err != nil {
			return err
		}
		fn(id, uint64(rx), uint64(tx))
	}
	return rows.Err()
}
