// Package master 实现主控端：白名单校验上报、管理员后台、SQLite 存储与前端页面。
package master

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math/bits"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"probe/internal/auth"
	"probe/internal/model"
	"probe/internal/store"
)

const (
	sidCookie     = "probe_sid"
	maxLoginFails = 5
	loginLockTime = time.Minute
	loginFailTTL  = 10 * time.Minute
)

// Options 主控配置。
type Options struct {
	DatabasePath  string        // SQLite 文件路径（必填）
	SessionTTL    time.Duration // 管理员登录有效期
	BootstrapUser string        // 首次启动自动创建的管理员用户名
	BootstrapPass string        // 首次启动自动创建的管理员密码，为空则网页初始化
}

// Server 主控实例。
type Server struct {
	stopCleanup context.CancelFunc
	workers     sync.WaitGroup

	opt   Options
	db    *store.Store
	mu    sync.RWMutex
	nodes map[string]*nodeState

	// writeMu 串行化上报写入与删除服务器，避免上报通过白名单校验后恰好被删除，
	// 导致删除完成后又被并发上报写回孤儿数据。锁顺序：writeMu -> mu。
	writeMu sync.Mutex

	// 单管理员的初始化、身份验证和改密串行执行，防止旧密码验证和会话签发跨越改密。
	authMu   sync.Mutex
	sessMu   sync.Mutex
	sessions map[string]session
	guard    map[string]*loginEntry

	// 掉线提醒（ntfy）配置与已提醒节点。alerted 记录节点 ID 到已提醒时最后上报时间（Unix 秒）的映射，
	// 并持久化到 settings 表，主控重启后不会对同一段离线重复提醒。
	// notifyGen 在配置变更时递增，避免配置变更前发出的提醒在清空记录后又写回已提醒状态。
	notifyMu   sync.RWMutex
	notify     NotifyConfig
	notifyGen  uint64
	alerted    map[string]int64
	ntfyClient *http.Client
}

type nodeState struct {
	Snap     model.Snapshot
	LastSeen time.Time
}

type session struct {
	user string
	exp  time.Time
}

type loginEntry struct {
	fails int
	until time.Time
}

// New 创建主控实例，打开数据库、恢复节点数据并按需初始化管理员。
func New(opt Options) (*Server, error) {
	if opt.SessionTTL <= 0 {
		opt.SessionTTL = 12 * time.Hour
	}
	if opt.BootstrapUser == "" {
		opt.BootstrapUser = "admin"
	}
	if opt.DatabasePath == "" {
		return nil, errors.New("必须指定 SQLite 数据文件路径")
	}

	db, err := store.Open(opt.DatabasePath)
	if err != nil {
		return nil, err
	}
	recs, err := db.LoadAll()
	if err != nil {
		db.Close()
		return nil, err
	}

	s := &Server{
		opt:        opt,
		db:         db,
		nodes:      map[string]*nodeState{},
		sessions:   map[string]session{},
		guard:      map[string]*loginEntry{},
		alerted:    map[string]int64{},
		ntfyClient: &http.Client{Timeout: ntfyTimeout},
	}
	for id, r := range recs {
		s.nodes[id] = &nodeState{Snap: r.Snap, LastSeen: r.LastSeen}
	}
	if raw, err := db.Setting(notifySettingKey); err != nil {
		log.Printf("读取掉线提醒配置失败: %v", err)
	} else if raw != "" {
		var cfg NotifyConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			log.Printf("解析掉线提醒配置失败: %v", err)
		} else if cfg, err = normalizeNotify(cfg); err != nil {
			log.Printf("掉线提醒配置无效，已暂停提醒: %v", err)
		} else {
			s.notify = cfg
		}
	}
	if raw, err := db.Setting(alertedSettingKey); err != nil {
		log.Printf("读取已提醒记录失败: %v", err)
	} else if raw != "" {
		if err := json.Unmarshal([]byte(raw), &s.alerted); err != nil {
			log.Printf("解析已提醒记录失败: %v", err)
			s.alerted = map[string]int64{}
		}
	}

	if opt.BootstrapPass != "" {
		cur, err := db.Admin()
		if err != nil {
			db.Close()
			return nil, err
		}
		if cur == nil {
			hash, err := auth.Hash(opt.BootstrapPass)
			if err != nil {
				db.Close()
				return nil, err
			}
			if err := db.SaveAdmin(opt.BootstrapUser, hash); err != nil {
				db.Close()
				return nil, err
			}
			log.Printf("已创建管理员账号 %s", opt.BootstrapUser)
		}
	}
	// 离线节点没有新的 Save 调用，也需要继续按时间归档及清理。
	ctx, cancel := context.WithCancel(context.Background())
	s.stopCleanup = cancel
	s.workers.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				s.expireAuth(now)
				if err := db.CompactIdle(now); err != nil {
					log.Printf("归档离线节点采样失败: %v", err)
				}
				s.checkOffline(now)
			}
		}
	})
	return s, nil
}

// Close 释放数据库连接。
func (s *Server) Close() error {
	s.stopCleanup()
	s.workers.Wait()
	return s.db.Close()
}

// Handler 返回注册好全部接口的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/report", s.handleReport)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/node", s.handleNode)
	mux.HandleFunc("/api/history", s.handleHistory)
	mux.HandleFunc("/api/traffic", s.handleTraffic)
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/api/admin/me", s.handleAdminMe)
	mux.HandleFunc("/api/admin/setup", s.handleAdminSetup)
	mux.HandleFunc("/api/admin/login", s.handleAdminLogin)
	mux.HandleFunc("/api/admin/logout", s.requireAdmin(s.handleAdminLogout))
	mux.HandleFunc("/api/admin/password", s.requireAdmin(s.handleAdminPassword))
	mux.HandleFunc("/api/admin/servers", s.requireAdmin(s.handleAdminServers))
	mux.HandleFunc("/api/admin/server", s.requireAdmin(s.handleAdminServer))
	mux.HandleFunc("/api/admin/notify", s.requireAdmin(s.handleAdminNotify))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { assets().ServeHTTP(w, r) })

	return mux
}

/* ---------------- 上报与快照 ---------------- */

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var snap model.Snapshot
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&snap); err != nil {
		httpErr(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	id := strings.TrimSpace(snap.ID)
	if id == "" {
		httpErr(w, http.StatusBadRequest, "缺少节点 ID")
		return
	}

	// 与删除服务器互斥：要么本次上报完整写入后再被删除，要么删除先完成、本次上报返回 403。
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec, err := s.db.GetServer(id)
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, http.StatusForbidden, "节点未在后台注册")
		return
	}
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取节点失败")
		return
	}

	key := r.Header.Get("X-Token")
	if key == "" {
		key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if subtle.ConstantTimeCompare([]byte(key), []byte(rec.Key)) != 1 {
		httpErr(w, http.StatusUnauthorized, "节点密钥不正确")
		return
	}

	snap.ID = rec.ID
	if err := s.add(snap); err != nil {
		log.Printf("节点 %s 上报写入失败: %v", snap.ID, err)
		httpErr(w, http.StatusInternalServerError, "保存上报失败")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// 调用方持有 writeMu。节点状态只在提交成功后整体替换，读者无需等待 SQLite。
func (s *Server) add(snap model.Snapshot) error {
	now := time.Now()
	snap.Time = now.Unix()
	s.mu.RLock()
	prev := s.nodes[snap.ID]
	s.mu.RUnlock()
	parts := trafficDelta(prev, &snap, now)

	p := model.Point{
		T:    snap.Time,
		CPU:  snap.CPU.Percent,
		Mem:  snap.Mem.Percent,
		Disk: snap.Disk.Percent,
		Rx:   snap.Net.RxRate,
		Tx:   snap.Net.TxRate,
		Temp: snap.Temp,
	}

	if err := s.db.Save(snap, p, parts); err != nil {
		return err
	}
	s.mu.Lock()
	s.nodes[snap.ID] = &nodeState{Snap: snap, LastSeen: now}
	s.mu.Unlock()
	s.clearAlert(snap.ID) // 恢复上报后，下一次掉线需要重新提醒
	return nil
}

// trafficDelta 只比较相同统计范围的有效读数。缺测期间保留基准和时间，随快照一起持久化。
func trafficDelta(prev *nodeState, snap *model.Snapshot, now time.Time) []store.TrafficSlice {
	n := &snap.Net
	n.LastValid = 0 // 基准时间只能来自主控
	if prev != nil && snap.Uptime > 0 && snap.Uptime < prev.Snap.Uptime {
		prev = nil // 主机重启
	}
	if n.Unavailable {
		*n = model.Net{Unavailable: true}
	}
	if prev == nil {
		return nil
	}

	old := prev.Snap.Net
	since := prev.LastSeen
	if old.Unavailable {
		if old.LastValid == 0 {
			return nil
		}
		since = time.Unix(old.LastValid, 0)
	}
	// 旧版 agent 读不到网卡时只会上报两个零。
	if n.Unavailable || (n.Scope == "" && n.RxBytes == 0 && n.TxBytes == 0 && (old.RxBytes != 0 || old.TxBytes != 0)) {
		*n = model.Net{Unavailable: true, LastValid: since.Unix(), Scope: old.Scope,
			RxBytes: old.RxBytes, TxBytes: old.TxBytes}
		return nil
	}
	if n.Scope != "" && old.Scope != "" && n.Scope != old.Scope {
		return nil
	}
	// 单方向计数回退时，另一方向的增量仍然有效。
	var rx, tx uint64
	if n.RxBytes >= old.RxBytes {
		rx = n.RxBytes - old.RxBytes
	}
	if n.TxBytes >= old.TxBytes {
		tx = n.TxBytes - old.TxBytes
	}
	if rx == 0 && tx == 0 {
		return nil
	}
	return splitTrafficByDay(since, now, rx, tx)
}

// splitTrafficByDay 把 [prev, now] 区间的流量增量按时间占比拆分到各个自然日，
// 避免主控停机期间累积的流量在恢复时整笔记到恢复当天（跨月同理）。
// prev 为零（首次上报）或区间非法时退化为整笔记到 now 当天。
func splitTrafficByDay(prev, now time.Time, rx, tx uint64) []store.TrafficSlice {
	prev, now = prev.Local(), now.Local()
	// 同日上报无需计算时间占比。先统一为本地时间，避免时钟回拨时混用单调时间。
	if prev.IsZero() || !now.After(prev) || (prev.Year() == now.Year() && prev.YearDay() == now.YearDay()) {
		return []store.TrafficSlice{{Day: now.Format("2006-01-02"), Rx: rx, Tx: tx}}
	}
	total := uint64(now.Sub(prev))
	// 按累计时长四舍五入，乘法使用宽整数，避免浮点舍入丢失字节。
	share := func(value, elapsed uint64) uint64 {
		hi, lo := bits.Mul64(value, elapsed)
		q, rem := bits.Div64(hi, lo, total)
		if rem*2 >= total {
			q++
		}
		return q
	}

	var out []store.TrafficSlice
	var gotRx, gotTx uint64
	for cur := prev; cur.Before(now); {
		y, m, d := cur.Date()
		next := time.Date(y, m, d+1, 0, 0, 0, 0, cur.Location())
		if !next.After(cur) {
			// 部分时区的夏令时切换会跳过午夜，确保循环继续向前。
			_, next = cur.ZoneBounds()
		}
		if next.IsZero() || !next.After(cur) || next.After(now) {
			next = now
		}
		passed := uint64(next.Sub(prev))
		wantRx := share(rx, passed)
		wantTx := share(tx, passed)
		if wantRx > gotRx || wantTx > gotTx {
			out = append(out, store.TrafficSlice{
				Day: cur.Format("2006-01-02"),
				Rx:  wantRx - gotRx,
				Tx:  wantTx - gotTx,
			})
		}
		gotRx, gotTx = wantRx, wantTx
		cur = next
	}
	return out
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	servers, err := s.db.ListServers()
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取节点列表失败")
		return
	}

	now := time.Now()
	traffic, terr := s.db.TrafficAll(now.Format("2006-01-02"), now.Format("2006-01"))
	if terr != nil {
		log.Printf("读取流量统计失败: %v", terr)
	}
	avg30, aerr := s.db.AveragesAll(now.Add(-30 * time.Minute).Unix())
	if aerr != nil {
		log.Printf("读取30分钟均值失败: %v", aerr)
	}

	views := make([]model.NodeView, 0, len(servers))
	s.mu.RLock()
	for _, srv := range servers {
		v := model.NodeView{
			Snapshot: model.Snapshot{ID: srv.ID},
			Name:     srv.Name,
			Traffic:  traffic[srv.ID],
			Avg30:    avg30[srv.ID],
		}
		if st, ok := s.nodes[srv.ID]; ok {
			v.Snapshot = st.Snap
			v.Online = online(st, now)
			v.LastSeen = st.LastSeen.Unix()
		}
		views = append(views, v)
	}
	s.mu.RUnlock()
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })

	writeJSON(w, map[string]any{"now": now.Unix(), "nodes": views})
}

// historyRanges 详情页支持的时间范围。
var historyRanges = map[string]time.Duration{
	"1h":  time.Hour,
	"6h":  6 * time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

func (s *Server) handleNode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 GET")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		httpErr(w, http.StatusBadRequest, "缺少节点 ID")
		return
	}
	srv, err := s.db.GetServer(id)
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, http.StatusNotFound, "节点未注册")
		return
	}
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取节点失败")
		return
	}

	now := time.Now()
	traffic, terr := s.db.TrafficForNode(id, now)
	if terr != nil {
		log.Printf("读取流量统计失败: %v", terr)
	}

	v := model.NodeView{
		Snapshot: model.Snapshot{ID: srv.ID},
		Name:     srv.Name,
		Traffic:  traffic,
	}
	s.mu.RLock()
	if st, ok := s.nodes[srv.ID]; ok {
		v.Snapshot = st.Snap
		v.Online = online(st, now)
		v.LastSeen = st.LastSeen.Unix()
	}
	s.mu.RUnlock()
	writeJSON(w, v)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 GET")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		httpErr(w, http.StatusBadRequest, "缺少节点 ID")
		return
	}

	key := r.URL.Query().Get("range")
	dur, ok := historyRanges[key]
	if key != "" && !ok {
		httpErr(w, http.StatusBadRequest, "不支持的时间范围")
		return
	}
	if _, err := s.db.GetServer(id); errors.Is(err, store.ErrNotFound) {
		httpErr(w, http.StatusNotFound, "节点未注册")
		return
	} else if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取节点失败")
		return
	}

	var pts []model.Point
	var err error
	if key == "" {
		// 兼容未指定时间范围的请求，直接查询最近的原始采样。
		pts, err = s.db.RecentHistory(id)
	} else {
		now := time.Now().Unix()
		pts, err = s.db.History(r.Context(), id, now-int64(dur.Seconds()), now, 480)
		// 前端以主控时间作为曲线右端，避免客户端时钟偏差影响缺口判断。
		w.Header().Set("X-Server-Now", strconv.FormatInt(now, 10))
	}
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取历史失败")
		return
	}
	// 历史曲线通常有数百个点。小响应直接返回，避免无谓压缩。
	w.Header().Add("Vary", "Accept-Encoding")
	if len(pts) >= 32 && acceptsGzip(r) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Encoding", "gzip")
		data, err := json.Marshal(pts)
		if err != nil {
			w.Header().Del("Content-Encoding")
			httpErr(w, http.StatusInternalServerError, "编码历史失败")
			return
		}
		w.Write(gzipBytes(append(data, '\n')))
		return
	}
	writeJSON(w, pts)
}

func (s *Server) handleTraffic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 GET")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		httpErr(w, http.StatusBadRequest, "缺少节点 ID")
		return
	}
	if _, err := s.db.GetServer(id); errors.Is(err, store.ErrNotFound) {
		httpErr(w, http.StatusNotFound, "节点未注册")
		return
	} else if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取节点失败")
		return
	}
	// 带 months 参数时返回按月汇总（最多最近 12 个月）
	if r.URL.Query().Has("months") {
		months, _ := strconv.Atoi(r.URL.Query().Get("months"))
		if months <= 0 {
			months = 12
		}
		list, err := s.db.TrafficMonthly(id, months)
		if err != nil {
			httpErr(w, http.StatusInternalServerError, "读取流量记录失败")
			return
		}
		writeJSON(w, list)
		return
	}

	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 {
		days = 14
	}
	list, err := s.db.TrafficDaily(id, days)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取流量记录失败")
		return
	}
	writeJSON(w, list)
}

/* ---------------- 管理员会话 ---------------- */

func (s *Server) sessionUser(r *http.Request) (string, bool) {
	c, err := r.Cookie(sidCookie)
	if err != nil || c.Value == "" {
		return "", false
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	sess, ok := s.sessions[c.Value]
	if !ok {
		return "", false
	}
	if time.Now().After(sess.exp) {
		delete(s.sessions, c.Value)
		return "", false
	}
	return sess.user, true
}

func (s *Server) newSession(user string) string {
	buf := make([]byte, 32)
	rand.Read(buf)
	sid := hex.EncodeToString(buf)

	s.sessMu.Lock()
	s.sessions[sid] = session{user: user, exp: time.Now().Add(s.opt.SessionTTL)}
	s.sessMu.Unlock()
	return sid
}

func (s *Server) expireAuth(now time.Time) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for k, v := range s.sessions {
		if !now.Before(v.exp) {
			delete(s.sessions, k)
		}
	}
	for ip, e := range s.guard {
		if !now.Before(e.until) {
			delete(s.guard, ip)
		}
	}
}

func (s *Server) requireAdmin(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := s.sessionUser(r)
		if !ok {
			writeJSONStatus(w, http.StatusUnauthorized, map[string]string{"error": "未登录或登录已过期"})
			return
		}
		h(w, r, user)
	}
}

func (s *Server) allowLogin(ip string) bool {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	e, ok := s.guard[ip]
	if !ok {
		return true
	}
	if time.Now().Before(e.until) {
		return e.fails < maxLoginFails
	}
	delete(s.guard, ip)
	return true
}

func (s *Server) noteLoginFail(ip string) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	e, ok := s.guard[ip]
	if !ok {
		e = &loginEntry{}
		s.guard[ip] = e
	}
	e.fails++
	e.until = time.Now().Add(loginFailTTL)
	if e.fails >= maxLoginFails {
		e.until = time.Now().Add(loginLockTime)
	}
}

func (s *Server) handleAdminMe(w http.ResponseWriter, r *http.Request) {
	adm, err := s.db.Admin()
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取管理员失败")
		return
	}
	user, ok := s.sessionUser(r)
	writeJSON(w, map[string]any{
		"setup":    adm == nil,
		"authed":   ok,
		"username": user,
	})
}

func (s *Server) handleAdminSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	adm, err := s.db.Admin()
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取管理员失败")
		return
	}
	if adm != nil {
		httpErr(w, http.StatusConflict, "管理员已初始化")
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if len(body.Username) < 2 {
		httpErr(w, http.StatusBadRequest, "用户名至少 2 个字符")
		return
	}
	if len(body.Password) < 6 {
		httpErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	hash, err := auth.Hash(body.Password)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "密码处理失败")
		return
	}
	if err := s.db.SaveAdmin(body.Username, hash); err != nil {
		httpErr(w, http.StatusInternalServerError, "保存管理员失败")
		return
	}
	s.dropCookiesAndLogin(w, body.Username)
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	ip := clientIP(r)
	if !s.allowLogin(ip) {
		httpErr(w, http.StatusTooManyRequests, "登录失败次数过多，请稍后再试")
		return
	}
	adm, err := s.db.Admin()
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取管理员失败")
		return
	}
	if adm == nil {
		httpErr(w, http.StatusBadRequest, "管理员尚未初始化")
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Username), []byte(adm.Username)) != 1 ||
		!auth.Verify(body.Password, adm.PassHash) {
		s.noteLoginFail(ip)
		httpErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	s.sessMu.Lock()
	delete(s.guard, ip)
	s.sessMu.Unlock()
	s.dropCookiesAndLogin(w, adm.Username)
}

func (s *Server) dropCookiesAndLogin(w http.ResponseWriter, user string) {
	sid := s.newSession(user)
	http.SetCookie(w, &http.Cookie{
		Name:     sidCookie,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.opt.SessionTTL.Seconds()),
	})
	writeJSON(w, map[string]any{"username": user})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodPost {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	if c, err := r.Cookie(sidCookie); err == nil {
		s.sessMu.Lock()
		delete(s.sessions, c.Value)
		s.sessMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sidCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminPassword(w http.ResponseWriter, r *http.Request, user string) {
	if r.Method != http.MethodPost {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var body struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if _, ok := s.sessionUser(r); !ok {
		httpErr(w, http.StatusUnauthorized, "未登录或登录已过期")
		return
	}
	adm, err := s.db.Admin()
	if err != nil || adm == nil {
		httpErr(w, http.StatusInternalServerError, "读取管理员失败")
		return
	}
	if !auth.Verify(body.Old, adm.PassHash) {
		httpErr(w, http.StatusUnauthorized, "原密码不正确")
		return
	}
	if len(body.New) < 6 {
		httpErr(w, http.StatusBadRequest, "新密码至少 6 位")
		return
	}
	hash, err := auth.Hash(body.New)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "密码处理失败")
		return
	}
	if err := s.db.SaveAdmin(adm.Username, hash); err != nil {
		httpErr(w, http.StatusInternalServerError, "保存密码失败")
		return
	}
	// 保留发起改密的会话，撤销其他设备的全部登录。
	current, _ := r.Cookie(sidCookie)
	s.sessMu.Lock()
	for sid := range s.sessions {
		if current == nil || sid != current.Value {
			delete(s.sessions, sid)
		}
	}
	s.sessMu.Unlock()
	log.Printf("管理员 %s 修改了密码", user)
	writeJSON(w, map[string]string{"ok": "密码已更新"})
}

/* ---------------- 服务器管理 ---------------- */

type adminServer struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Key       string `json:"key"`
	CreatedAt int64  `json:"created_at"`
	Online    bool   `json:"online"`
	LastSeen  int64  `json:"last_seen"`
	Host      string `json:"host"`
	OS        string `json:"os"`
	*adminMetrics
}

type adminMetrics struct {
	CPU     float64       `json:"cpu"`
	Mem     float64       `json:"mem"`
	Traffic model.Traffic `json:"traffic"`
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func (s *Server) handleAdminServers(w http.ResponseWriter, r *http.Request, _ string) {
	switch r.Method {
	case http.MethodGet:
		servers, err := s.db.ListServers()
		if err != nil {
			httpErr(w, http.StatusInternalServerError, "读取服务器失败")
			return
		}
		now := time.Now()
		// 后台列表只展示基础信息。保留完整响应供旧客户端使用。
		compact := r.URL.Query().Get("compact") == "1"
		var traffic map[string]model.Traffic
		if !compact {
			traffic, err = s.db.TrafficAll(now.Format("2006-01-02"), now.Format("2006-01"))
			if err != nil {
				log.Printf("读取流量统计失败: %v", err)
			}
		}
		out := make([]adminServer, 0, len(servers))
		s.mu.RLock()
		for _, srv := range servers {
			item := adminServer{
				ID: srv.ID, Name: srv.Name, Key: srv.Key, CreatedAt: srv.CreatedAt,
			}
			if !compact {
				item.adminMetrics = &adminMetrics{Traffic: traffic[srv.ID]}
			}
			if st, ok := s.nodes[srv.ID]; ok {
				item.Online = online(st, now)
				item.LastSeen = st.LastSeen.Unix()
				item.Host = st.Snap.Host.Name
				item.OS = st.Snap.Host.OS
				if !compact {
					item.CPU = st.Snap.CPU.Percent
					item.Mem = st.Snap.Mem.Percent
				}
			}
			out = append(out, item)
		}
		s.mu.RUnlock()
		writeJSON(w, out)

	case http.MethodPost:
		var body struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			httpErr(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		id := strings.TrimSpace(body.ID)
		name := strings.TrimSpace(body.Name)
		if id == "" {
			id = name
		}
		if name == "" {
			name = id
		}
		if !idPattern.MatchString(id) {
			httpErr(w, http.StatusBadRequest, "节点 ID 只允许字母、数字、点、下划线、短横线，且不超过 64 字符")
			return
		}
		key := randomKey()
		if err := s.db.CreateServer(id, name, key); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				httpErr(w, http.StatusConflict, "该节点 ID 已存在")
				return
			}
			httpErr(w, http.StatusInternalServerError, "添加服务器失败")
			return
		}
		log.Printf("管理员添加服务器 %s(%s)", name, id)
		writeJSONStatus(w, http.StatusCreated, adminServer{
			ID: id, Name: name, Key: key, CreatedAt: time.Now().Unix(), adminMetrics: &adminMetrics{},
		})

	default:
		httpErr(w, http.StatusMethodNotAllowed, "不支持的方法")
	}
}

func (s *Server) handleAdminServer(w http.ResponseWriter, r *http.Request, _ string) {
	switch r.Method {
	case http.MethodDelete:
		s.deleteAdminServer(w, r)
	case http.MethodPatch, http.MethodPut:
		s.renameAdminServer(w, r)
	default:
		httpErr(w, http.StatusMethodNotAllowed, "只支持 DELETE / PATCH")
	}
}

func (s *Server) renameAdminServer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		id = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	name := strings.TrimSpace(body.Name)
	if id == "" {
		httpErr(w, http.StatusBadRequest, "缺少节点 ID")
		return
	}
	if name == "" {
		httpErr(w, http.StatusBadRequest, "显示名称不能为空")
		return
	}
	if len([]rune(name)) > 64 {
		httpErr(w, http.StatusBadRequest, "显示名称不能超过 64 个字符")
		return
	}
	if err := s.db.RenameServer(id, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpErr(w, http.StatusNotFound, "服务器不存在")
			return
		}
		httpErr(w, http.StatusInternalServerError, "修改失败")
		return
	}
	log.Printf("管理员修改服务器 %s 显示名称为 %s", id, name)
	writeJSON(w, map[string]any{"id": id, "name": name})
}

func (s *Server) deleteAdminServer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		httpErr(w, http.StatusMethodNotAllowed, "只支持 DELETE")
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		httpErr(w, http.StatusBadRequest, "缺少节点 ID")
		return
	}

	// 与上报写入互斥，保证删除后不会残留并发上报写入的数据
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.db.GetServer(id); errors.Is(err, store.ErrNotFound) {
		httpErr(w, http.StatusNotFound, "服务器不存在")
		return
	}
	if err := s.db.DeleteServer(id); err != nil {
		httpErr(w, http.StatusInternalServerError, "删除失败")
		return
	}

	s.mu.Lock()
	delete(s.nodes, id)
	s.mu.Unlock()
	s.clearAlert(id)

	log.Printf("管理员删除服务器 %s", id)
	w.WriteHeader(http.StatusNoContent)
}

/* ---------------- 工具函数 ---------------- */

func online(st *nodeState, now time.Time) bool {
	iv := st.Snap.Interval
	if iv <= 0 {
		iv = 5
	}
	limit := time.Duration(iv*3) * time.Second
	if limit < 15*time.Second {
		limit = 15 * time.Second
	}
	return now.Sub(st.LastSeen) <= limit
}

func randomKey() string {
	buf := make([]byte, 16)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeJSON(w http.ResponseWriter, v any) {
	writeJSONStatus(w, http.StatusOK, v)
}

func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	writeJSONStatus(w, code, map[string]string{"error": msg})
}
