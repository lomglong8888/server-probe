package store

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"probe/internal/model"
)

const (
	rawRetention    = 24 * time.Hour
	hourlyRetention = 30 * 24 * time.Hour
)

// compactNode 与 Save 共用事务。以累计值和样本数保存均值，允许同一小时分批归档。
// 温度为零表示没有读数，不计入温度的分母。
func compactNode(tx *sql.Tx, id string, now int64) error {
	cutoff := now - int64(rawRetention.Seconds())
	oldest := now - int64(hourlyRetention.Seconds())
	_, err := tx.Exec(`
		INSERT INTO samples_hourly
			(node_id, hour, n, ts_sum, cpu_sum, mem_sum, disk_sum, rx_sum, tx_sum, temp_sum, temp_n)
		SELECT node_id, ts / 3600 * 3600, COUNT(*), SUM(ts),
		       SUM(cpu), SUM(mem), SUM(disk), SUM(rx), SUM(tx),
		       SUM(CASE WHEN temp > 0 THEN temp ELSE 0 END), COUNT(*) FILTER (WHERE temp > 0)
		FROM samples
		WHERE node_id = ? AND ts >= ? AND ts < ?
		GROUP BY node_id, ts / 3600
		ON CONFLICT(node_id, hour) DO UPDATE SET
			n = n + excluded.n, ts_sum = ts_sum + excluded.ts_sum,
			cpu_sum = cpu_sum + excluded.cpu_sum, mem_sum = mem_sum + excluded.mem_sum,
			disk_sum = disk_sum + excluded.disk_sum, rx_sum = rx_sum + excluded.rx_sum,
			tx_sum = tx_sum + excluded.tx_sum, temp_sum = temp_sum + excluded.temp_sum,
			temp_n = temp_n + excluded.temp_n`, id, oldest, cutoff)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM samples WHERE node_id = ? AND ts < ?`, id, cutoff); err != nil {
		return err
	}
	// 只清除整个小时都已过期的桶，查询时再按实际采样的平均时间裁剪。
	_, err = tx.Exec(`DELETE FROM samples_hourly WHERE node_id = ? AND hour < ?`, id, oldest/3600*3600)
	return err
}

// compactAll 在启动时也处理旧库中只剩采样、没有快照的节点。
func (s *Store) compactAll(now time.Time) error {
	return s.compactNodes(now, `SELECT node_id FROM samples UNION SELECT node_id FROM samples_hourly`)
}

// CompactIdle 补处理已停止上报的节点。活跃节点在 Save 时已完成归档。
func (s *Store) CompactIdle(now time.Time) error {
	// 两个 EXISTS 走节点与时间的组合索引。没有到期数据时跳过写事务。
	return s.compactNodes(now, `
		SELECT id FROM nodes WHERE last_seen < ? AND (
			EXISTS (SELECT 1 FROM samples WHERE node_id = nodes.id AND ts < ?)
			OR EXISTS (SELECT 1 FROM samples_hourly WHERE node_id = nodes.id AND hour < ?)
		)`, now.Add(-time.Minute).Unix(), now.Add(-rawRetention).Unix(),
		now.Add(-hourlyRetention).Unix()/3600*3600)
}

func (s *Store) compactNodes(now time.Time, query string, args ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// 每个节点单独提交，避免升级大库时所有节点的写入挤在一个 WAL 事务里。
	for _, id := range ids {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if err := compactNode(tx, id, now.Unix()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// RecentHistory 按时间升序返回最近 720 个原始采样点，保持无 range 接口的返回格式。
func (s *Store) RecentHistory(nodeID string) ([]model.Point, error) {
	rows, err := s.db.Query(`
		SELECT ts, cpu, mem, disk, rx, tx, temp FROM samples
		WHERE node_id = ? ORDER BY ts DESC, rowid DESC LIMIT 720`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Point{}
	for rows.Next() {
		if len(out) == 0 {
			out = make([]model.Point, 0, 720)
		}
		var p model.Point
		if err := rows.Scan(&p.T, &p.CPU, &p.Mem, &p.Disk, &p.Rx, &p.Tx, &p.Temp); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	slices.Reverse(out)
	return out, rows.Err()
}

// History 合并小时汇总和近期原始采样。按原始样本数加权，避免同一时间桶中
// 只有几次上报的片段与完整一小时占相同权重。没有数据的时段不补点。
func (s *Store) History(ctx context.Context, nodeID string, from, to int64, maxPoints int) ([]model.Point, error) {
	if maxPoints <= 0 {
		maxPoints = 480
	}
	if to <= from {
		return nil, nil
	}
	bucket := max(int64(1), (to-from)/int64(maxPoints))
	rows, err := s.db.QueryContext(ctx, `
		WITH points(t, n, ts_sum, cpu, mem, disk, rx, tx, temp, temp_n, hourly) AS (
			SELECT ts, 1, ts, cpu, mem, disk, rx, tx,
			       CASE WHEN temp > 0 THEN temp ELSE 0 END, temp > 0, 0
			FROM samples WHERE node_id = ? AND ts BETWEEN ? AND ?
			UNION ALL
			SELECT ts_sum / n, n, ts_sum, cpu_sum, mem_sum, disk_sum, rx_sum, tx_sum, temp_sum, temp_n, 1
			FROM samples_hourly
			WHERE node_id = ? AND hour BETWEEN ? AND ? AND ts_sum / n BETWEEN ? AND ?
		)
		SELECT SUM(ts_sum) / SUM(n), SUM(cpu) / SUM(n), SUM(mem) / SUM(n),
		       SUM(disk) / SUM(n), SUM(rx) / SUM(n), SUM(tx) / SUM(n),
		       COALESCE(SUM(temp) / NULLIF(SUM(temp_n), 0), 0), MAX(hourly)
		FROM points GROUP BY t / ? ORDER BY 1`,
		nodeID, from, to, nodeID, from/3600*3600, to, from, to, bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Point{}
	for rows.Next() {
		if len(out) == 0 {
			out = make([]model.Point, 0, min(maxPoints, 720)+1)
		}
		var p model.Point
		if err := rows.Scan(&p.T, &p.CPU, &p.Mem, &p.Disk, &p.Rx, &p.Tx, &p.Temp, &p.Hourly); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
