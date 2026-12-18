// Package master 实现主控端：白名单校验上报、管理员后台、SQLite 存储与前端页面。
package master

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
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
	"probe/web"
)

const (
	sidCookie     = "probe_sid"
	maxLoginFails = 5
	loginLockTime = time.Minute
)

// Options 主控配置。
type Options struct {
	DatabasePath  string        // SQLite 文件路径（必填）
	HistoryLimit  int           // 主控内存中每节点保留的历史点数（首页曲线）
	Retention     time.Duration // 历史采样在数据库中的保留时长（详情页历史）
	SessionTTL    time.Duration // 管理员登录有效期
	BootstrapUser string        // 首次启动自动创建的管理员用户名
	BootstrapPass string        // 首次启动自动创建的管理员密码，为空则网页初始化
}

// Server 主控实例。
type Server struct {
	opt   Options
	db    *store.Store
	mu    sync.RWMutex
	nodes map[string]*nodeState

	// writeMu 串行化上报写入与删除服务器，避免上报通过白名单校验后恰好被删除，
	// 导致删除完成后又被并发上报写回孤儿数据。锁顺序：writeMu -> mu。
	writeMu sync.Mutex

	sessMu   sync.Mutex
	sessions map[string]session
	guard    map[string]*loginEntry
}

type nodeState struct {
	Snap     model.Snapshot
	LastSeen time.Time
	History  []model.Point
	prevRx   uint64 // 上一轮的累计网卡计数，用于计算增量
	prevTx   uint64
	hasPrev  bool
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
	if opt.HistoryLimit <= 0 {
		opt.HistoryLimit = 720
	}
	if opt.SessionTTL <= 0 {
		opt.SessionTTL = 12 * time.Hour
	}
	if opt.Retention <= 0 {
		opt.Retention = 7 * 24 * time.Hour
	}
	if opt.BootstrapUser == "" {
		opt.BootstrapUser = "admin"
	}
	if opt.DatabasePath == "" {
		return nil, errors.New("必须指定 SQLite 数据文件路径")
	}

	db, err := store.Open(opt.DatabasePath, opt.Retention)
	if err != nil {
		return nil, err
	}
	recs, err := db.LoadAll(opt.HistoryLimit)
	if err != nil {
		db.Close()
		return nil, err
	}

	s := &Server{
		opt:      opt,
		db:       db,
		nodes:    map[string]*nodeState{},
		sessions: map[string]session{},
		guard:    map[string]*loginEntry{},
	}
	for id, r := range recs {
		st := &nodeState{Snap: r.Snap, LastSeen: r.LastSeen, History: r.History}
		// 重启后继续用上次的累计计数作为基准，避免漏算或重复计算
		if r.Snap.Net.RxBytes > 0 || r.Snap.Net.TxBytes > 0 {
			st.prevRx, st.prevTx, st.hasPrev = r.Snap.Net.RxBytes, r.Snap.Net.TxBytes, true
		}
		s.nodes[id] = st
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
	return s, nil
}

// Close 释放数据库连接。
func (s *Server) Close() error {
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

	mux.HandleFunc("/admin", s.serveAdmin)
	mux.HandleFunc("/node", s.serveNode)
	mux.Handle("/", http.FileServer(http.FS(web.FS)))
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
	s.add(snap)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) add(snap model.Snapshot) {
	now := time.Now()
	snap.Time = now.Unix()

	p := model.Point{
		T:    snap.Time,
		CPU:  snap.CPU.Percent,
		Mem:  snap.Mem.Percent,
		Disk: snap.Disk.Percent,
		Rx:   snap.Net.RxRate,
		Tx:   snap.Net.TxRate,
		Temp: snap.Temp,
	}

	var dRx, dTx uint64
	s.mu.Lock()
	st, ok := s.nodes[snap.ID]
	if !ok {
		st = &nodeState{}
		s.nodes[snap.ID] = st
	}
	// 网卡累计计数只增不减；变小说明机器重启，跳过这一次增量
	if st.hasPrev && snap.Net.RxBytes >= st.prevRx && snap.Net.TxBytes >= st.prevTx {
		dRx = snap.Net.RxBytes - st.prevRx
		dTx = snap.Net.TxBytes - st.prevTx
	}
	st.prevRx, st.prevTx, st.hasPrev = snap.Net.RxBytes, snap.Net.TxBytes, true
	st.Snap = snap
	st.LastSeen = now
	st.History = append(st.History, p)
	if len(st.History) > s.opt.HistoryLimit {
		st.History = append([]model.Point(nil), st.History[len(st.History)-s.opt.HistoryLimit:]...)
	}
	s.mu.Unlock()

	if err := s.db.Save(snap, p); err != nil {
		log.Printf("写入数据库失败: %v", err)
	}
	if dRx > 0 || dTx > 0 {
		if err := s.db.AddTraffic(snap.ID, now.Format("2006-01-02"), dRx, dTx); err != nil {
			log.Printf("写入流量统计失败: %v", err)
		}
	}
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

	s.mu.RLock()
	defer s.mu.RUnlock()

	views := make([]model.NodeView, 0, len(servers))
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
	traffic, terr := s.db.TrafficAll(now.Format("2006-01-02"), now.Format("2006-01"))
	if terr != nil {
		log.Printf("读取流量统计失败: %v", terr)
	}

	v := model.NodeView{
		Snapshot: model.Snapshot{ID: srv.ID},
		Name:     srv.Name,
		Traffic:  traffic[srv.ID],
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

	// 带 range 参数时从 SQLite 读取指定时间范围并降采样，用于详情页历史曲线
	if key := r.URL.Query().Get("range"); key != "" {
		dur, ok := historyRanges[key]
		if !ok {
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
		now := time.Now().Unix()
		pts, err := s.db.History(id, now-int64(dur.Seconds()), now, 480)
		if err != nil {
			httpErr(w, http.StatusInternalServerError, "读取历史失败")
			return
		}
		// 前端用该时间戳作为时间轴右端，避免客户端时钟偏差影响缺口判断
		w.Header().Set("X-Server-Now", strconv.FormatInt(now, 10))
		writeJSON(w, pts)
		return
	}

	// 无 range 参数：返回内存中最近的历史点，供首页曲线轮询
	s.mu.RLock()
	st, ok := s.nodes[id]
	var pts []model.Point
	if ok {
		pts = append(pts, st.History...)
	}
	s.mu.RUnlock()

	if !ok {
		if _, err := s.db.GetServer(id); errors.Is(err, store.ErrNotFound) {
			httpErr(w, http.StatusNotFound, "节点未注册")
			return
		}
		writeJSON(w, []model.Point{})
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

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	s.serveHTML(w, r, "admin.html")
}

func (s *Server) serveNode(w http.ResponseWriter, r *http.Request) {
	s.serveHTML(w, r, "node.html")
}

func (s *Server) serveHTML(w http.ResponseWriter, r *http.Request, name string) {
	base := "/" + strings.TrimSuffix(name, ".html")
	if r.URL.Path != base && r.URL.Path != base+"/" {
		http.NotFound(w, r)
		return
	}
	b, err := fs.ReadFile(web.FS, name)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "页面缺失")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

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
	// 顺手清理过期会话
	for k, v := range s.sessions {
		if time.Now().After(v.exp) {
			delete(s.sessions, k)
		}
	}
	s.sessMu.Unlock()
	return sid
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
		return false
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
	if e.fails >= maxLoginFails {
		e.until = time.Now().Add(loginLockTime)
		e.fails = 0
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
	adm, err := s.db.Admin()
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "读取管理员失败")
		return
	}
	if adm != nil {
		httpErr(w, http.StatusConflict, "管理员已初始化")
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
	ip := clientIP(r)
	if !s.allowLogin(ip) {
		httpErr(w, http.StatusTooManyRequests, "登录失败次数过多，请稍后再试")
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
	log.Printf("管理员 %s 修改了密码", user)
	writeJSON(w, map[string]string{"ok": "密码已更新"})
}

/* ---------------- 服务器管理 ---------------- */

type adminServer struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Key       string        `json:"key"`
	CreatedAt int64         `json:"created_at"`
	Online    bool          `json:"online"`
	LastSeen  int64         `json:"last_seen"`
	Host      string        `json:"host"`
	OS        string        `json:"os"`
	CPU       float64       `json:"cpu"`
	Mem       float64       `json:"mem"`
	Traffic   model.Traffic `json:"traffic"`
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
		traffic, terr := s.db.TrafficAll(now.Format("2006-01-02"), now.Format("2006-01"))
		if terr != nil {
			log.Printf("读取流量统计失败: %v", terr)
		}
		out := make([]adminServer, 0, len(servers))
		s.mu.RLock()
		for _, srv := range servers {
			item := adminServer{
				ID: srv.ID, Name: srv.Name, Key: srv.Key, CreatedAt: srv.CreatedAt,
				Traffic: traffic[srv.ID],
			}
			if st, ok := s.nodes[srv.ID]; ok {
				item.Online = online(st, now)
				item.LastSeen = st.LastSeen.Unix()
				item.Host = st.Snap.Host.Name
				item.OS = st.Snap.Host.OS
				item.CPU = st.Snap.CPU.Percent
				item.Mem = st.Snap.Mem.Percent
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
			ID: id, Name: name, Key: key, CreatedAt: time.Now().Unix(),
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
