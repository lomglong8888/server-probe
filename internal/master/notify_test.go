package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"probe/internal/model"
)

type ntfyCall struct {
	auth string
	body map[string]any
}

// fakeNtfy 记录主控发出的 ntfy 请求，并按 status（为空时返回 200）返回响应。
func fakeNtfy(t *testing.T, status *atomic.Int32) (*httptest.Server, func() []ntfyCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []ntfyCall
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("ntfy 请求体解析失败: %v", err)
		}
		code := http.StatusOK
		if status != nil {
			code = int(status.Load())
		}
		mu.Lock()
		calls = append(calls, ntfyCall{auth: r.Header.Get("Authorization"), body: body})
		mu.Unlock()
		if code != http.StatusOK {
			http.Error(w, "boom", code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"test"}`))
	}))
	t.Cleanup(ts.Close)
	return ts, func() []ntfyCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]ntfyCall(nil), calls...)
	}
}

func setOffline(s *Server, id string, lastSeen time.Time) {
	s.mu.Lock()
	s.nodes[id] = &nodeState{Snap: model.Snapshot{ID: id}, LastSeen: lastSeen}
	s.mu.Unlock()
}

func isAlerted(s *Server, id string) bool {
	s.notifyMu.RLock()
	defer s.notifyMu.RUnlock()
	_, ok := s.alerted[id]
	return ok
}

func TestOfflineNotifyOncePerEpisode(t *testing.T) {
	s := testMaster(t, ":memory:")
	if err := s.db.CreateServer("web-01", "北京 Web 01", "k1"); err != nil {
		t.Fatal(err)
	}
	// 未上报过的节点不提醒。
	if err := s.db.CreateServer("pending-01", "待接入", "k2"); err != nil {
		t.Fatal(err)
	}
	ts, calls := fakeNtfy(t, nil)
	if err := s.saveNotify(NotifyConfig{Enabled: true, Server: ts.URL, Topic: "probe_alerts", Token: "tk_test", Minutes: 20}); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	setOffline(s, "web-01", base)

	// 恰好 20 分钟不算超过。
	s.checkOffline(base.Add(20 * time.Minute))
	if n := len(calls()); n != 0 {
		t.Fatalf("阈值边界发送了 %d 条提醒", n)
	}

	// 超过 20 分钟发送一次。
	s.checkOffline(base.Add(21 * time.Minute))
	got := calls()
	if len(got) != 1 {
		t.Fatalf("想要 1 条提醒，实际 %d", len(got))
	}
	c := got[0]
	if c.auth != "Bearer tk_test" || c.body["topic"] != "probe_alerts" || c.body["title"] != "服务器掉线提醒" {
		t.Fatalf("ntfy 请求异常: %+v", c)
	}
	if p, ok := c.body["priority"].(float64); !ok || p != 4 {
		t.Fatalf("优先级异常: %v", c.body["priority"])
	}
	msg, _ := c.body["message"].(string)
	if !strings.Contains(msg, "北京 Web 01（web-01）") || !strings.Contains(msg, "已离线 21 分钟") {
		t.Fatalf("消息内容: %q", msg)
	}

	// 持续离线不重复提醒。
	s.checkOffline(base.Add(2 * time.Hour))
	if n := len(calls()); n != 1 {
		t.Fatalf("持续离线重复提醒: %d", n)
	}

	// 恢复上报后再次离线，需要重新提醒。
	if err := s.add(model.Snapshot{ID: "web-01"}); err != nil {
		t.Fatal(err)
	}
	setOffline(s, "web-01", base)
	s.checkOffline(base.Add(25 * time.Minute))
	if n := len(calls()); n != 2 {
		t.Fatalf("恢复后再次离线未提醒: %d", n)
	}

	// 关闭提醒后不再发送。
	if err := s.saveNotify(NotifyConfig{Enabled: false, Server: ts.URL, Topic: "probe_alerts", Minutes: 20}); err != nil {
		t.Fatal(err)
	}
	s.checkOffline(base.Add(time.Hour))
	if n := len(calls()); n != 2 {
		t.Fatalf("停用后仍发送: %d", n)
	}
}

func TestOfflineNotifyRetryAndConfigReset(t *testing.T) {
	s := testMaster(t, ":memory:")
	if err := s.db.CreateServer("web-01", "Web 01", "k1"); err != nil {
		t.Fatal(err)
	}
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	ts, calls := fakeNtfy(t, &status)
	cfg := NotifyConfig{Enabled: true, Server: ts.URL, Topic: "probe_alerts", Minutes: 20}
	if err := s.saveNotify(cfg); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-30 * time.Minute)
	setOffline(s, "web-01", base)
	now := base.Add(30 * time.Minute)

	// 首次发送失败不标记，下一轮重试。
	s.checkOffline(now)
	if n := len(calls()); n != 1 {
		t.Fatalf("首次尝试: %d", n)
	}
	if isAlerted(s, "web-01") {
		t.Fatal("发送失败不应标记为已提醒")
	}
	status.Store(http.StatusOK)
	s.checkOffline(now)
	if n := len(calls()); n != 2 || !isAlerted(s, "web-01") {
		t.Fatalf("重试失败: calls=%d alerted=%v", len(calls()), isAlerted(s, "web-01"))
	}
	s.checkOffline(now)
	if n := len(calls()); n != 2 {
		t.Fatalf("成功后重复发送: %d", n)
	}

	// 修改配置会清空已提醒记录，让仍离线节点按新配置重新提醒。
	if err := s.saveNotify(NotifyConfig{Enabled: true, Server: ts.URL, Topic: "another_topic", Minutes: 10}); err != nil {
		t.Fatal(err)
	}
	if isAlerted(s, "web-01") {
		t.Fatal("配置变更未清空已提醒记录")
	}
	s.checkOffline(now)
	if n := len(calls()); n != 3 || calls()[2].body["topic"] != "another_topic" {
		t.Fatalf("配置变更后未按新频道提醒: %d", len(calls()))
	}
}

func TestNotifyAdminAPI(t *testing.T) {
	s := testMaster(t, ":memory:")
	adminRequest(t, s, "notify", "", nil, 401)

	cookie := adminRequest(t, s, "setup", testAccount, nil, 200).Result().Cookies()[0]
	w := adminRequest(t, s, "notify", "", cookie, 200)
	var cfg NotifyConfig
	if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled || cfg.Server != defaultNtfyServer || cfg.Minutes != defaultOfflineMins {
		t.Fatalf("默认配置异常: %+v", cfg)
	}

	for _, body := range []string{
		`{"enabled":true,"server":"ftp://ntfy.sh","topic":"ok"}`,
		`{"enabled":true,"topic":"bad topic!"}`,
		`{"enabled":true,"topic":""}`,
		`{"enabled":true,"topic":"ok","minutes":2000}`,
		`{"enabled":true,"topic":"ok","token":"tk\nbad"}`,
	} {
		adminRequest(t, s, "notify", body, cookie, 400)
	}

	body := `{"enabled":true,"server":"https://ntfy.example.com/","topic":"probe_alerts","token":"tk_1","minutes":20}`
	w = adminRequest(t, s, "notify", body, cookie, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.Server != "https://ntfy.example.com" || cfg.Topic != "probe_alerts" || cfg.Token != "tk_1" || cfg.Minutes != 20 {
		t.Fatalf("保存结果异常: %+v", cfg)
	}
	w = adminRequest(t, s, "notify", "", cookie, 200)
	var loaded NotifyConfig
	if err := json.Unmarshal(w.Body.Bytes(), &loaded); err != nil || loaded != cfg {
		t.Fatalf("读取配置不一致: %+v, %v", loaded, err)
	}
}

func TestNotifyConfigPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.db")
	s := testMaster(t, path)
	want := NotifyConfig{Enabled: true, Server: "https://ntfy.example.com", Topic: "probe_alerts", Token: "tk_1", Minutes: 20}
	if err := s.saveNotify(want); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testMaster(t, path)
	if got := s.notifyConfig(); got != want {
		t.Fatalf("重启后配置: %+v, want %+v", got, want)
	}
}

func TestAlertedPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.db")
	s := testMaster(t, path)
	if err := s.db.CreateServer("web-01", "Web 01", "k1"); err != nil {
		t.Fatal(err)
	}
	ts, calls := fakeNtfy(t, nil)
	if err := s.saveNotify(NotifyConfig{Enabled: true, Server: ts.URL, Topic: "probe_alerts", Minutes: 20}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	setOffline(s, "web-01", base)
	s.checkOffline(base.Add(21 * time.Minute))
	if n := len(calls()); n != 1 {
		t.Fatalf("首次提醒: %d", n)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启后同一段离线不再重复提醒。
	s = testMaster(t, path)
	if !isAlerted(s, "web-01") {
		t.Fatal("重启后已提醒记录丢失")
	}
	setOffline(s, "web-01", base)
	s.checkOffline(base.Add(2 * time.Hour))
	if n := len(calls()); n != 1 {
		t.Fatalf("重启后重复提醒: %d", n)
	}

	// 恢复上报后再次离线，需要重新提醒并持久化新记录。
	if err := s.add(model.Snapshot{ID: "web-01"}); err != nil {
		t.Fatal(err)
	}
	if isAlerted(s, "web-01") {
		t.Fatal("恢复上报后未清除已提醒记录")
	}
	setOffline(s, "web-01", base)
	s.checkOffline(base.Add(25 * time.Minute))
	if n := len(calls()); n != 2 {
		t.Fatalf("恢复后再次离线未提醒: %d", n)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testMaster(t, path)
	if !isAlerted(s, "web-01") {
		t.Fatal("再次提醒后记录未持久化")
	}
	setOffline(s, "web-01", base)
	s.checkOffline(base.Add(3 * time.Hour))
	if n := len(calls()); n != 2 {
		t.Fatalf("重启后再次重复提醒: %d", n)
	}
}
