package master

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	notifySettingKey   = "offline_notify"
	alertedSettingKey  = "offline_alerted"
	defaultNtfyServer  = "https://ntfy.sh"
	defaultOfflineMins = 20
	ntfyTimeout        = 10 * time.Second
	maxOfflineMinutes  = 1440
)

var ntfyTopicPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// NotifyConfig 通过 ntfy 频道发送掉线提醒的配置，持久化在 settings 表中。
type NotifyConfig struct {
	Enabled bool   `json:"enabled"`
	Server  string `json:"server"`  // ntfy 服务地址，默认 https://ntfy.sh
	Topic   string `json:"topic"`   // 频道名称
	Token   string `json:"token"`   // 访问令牌，公开频道留空
	Minutes int    `json:"minutes"` // 离线超过该分钟数后提醒
}

// normalizeNotify 校验并补齐缺省值。
func normalizeNotify(cfg NotifyConfig) (NotifyConfig, error) {
	cfg.Server = strings.TrimRight(strings.TrimSpace(cfg.Server), "/")
	if cfg.Server == "" {
		cfg.Server = defaultNtfyServer
	}
	u, err := url.Parse(cfg.Server)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return cfg, errors.New("ntfy 服务地址需为 http:// 或 https:// 开头的完整地址")
	}
	cfg.Topic = strings.TrimSpace(cfg.Topic)
	if cfg.Topic != "" && !ntfyTopicPattern.MatchString(cfg.Topic) {
		return cfg, errors.New("ntfy 频道名只允许字母、数字、下划线和短横线，且不超过 64 个字符")
	}
	if cfg.Enabled && cfg.Topic == "" {
		return cfg, errors.New("启用掉线提醒时必须填写 ntfy 频道名")
	}
	cfg.Token = strings.TrimSpace(cfg.Token)
	if strings.ContainsAny(cfg.Token, "\r\n") {
		return cfg, errors.New("ntfy 访问令牌不能包含换行")
	}
	if cfg.Minutes == 0 {
		cfg.Minutes = defaultOfflineMins
	}
	if cfg.Minutes < 1 || cfg.Minutes > maxOfflineMinutes {
		return cfg, fmt.Errorf("离线提醒阈值需在 1～%d 分钟之间", maxOfflineMinutes)
	}
	return cfg, nil
}

func (s *Server) notifyConfig() NotifyConfig {
	s.notifyMu.RLock()
	defer s.notifyMu.RUnlock()
	return s.notify
}

// saveNotify 持久化配置并立即生效。配置变更后清空已提醒记录，
// 让当前仍离线的节点按新配置重新评估一次。
func (s *Server) saveNotify(cfg NotifyConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := s.db.SaveSetting(notifySettingKey, string(raw)); err != nil {
		return err
	}
	s.notifyMu.Lock()
	s.notify = cfg
	s.notifyGen++
	clear(s.alerted)
	if err := s.persistAlertedLocked(); err != nil {
		log.Printf("清空已提醒记录失败: %v", err)
	}
	s.notifyMu.Unlock()
	return nil
}

// persistAlertedLocked 把已提醒记录写入 settings 表，调用方需持有 notifyMu。
func (s *Server) persistAlertedLocked() error {
	raw, err := json.Marshal(s.alerted)
	if err != nil {
		return err
	}
	return s.db.SaveSetting(alertedSettingKey, string(raw))
}

// clearAlert 节点恢复上报或被删除时重置其离线提醒状态。
func (s *Server) clearAlert(id string) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	if _, ok := s.alerted[id]; !ok {
		return
	}
	delete(s.alerted, id)
	if err := s.persistAlertedLocked(); err != nil {
		log.Printf("清除节点 %s 已提醒记录失败: %v", id, err)
	}
}

// checkOffline 找出离线超过阈值的节点，向 ntfy 频道发送掉线提醒。
// 同一节点持续离线期间只提醒一次（已提醒记录持久化，重启后不重复）；
// 发送失败不标记，下一轮继续重试。
func (s *Server) checkOffline(now time.Time) {
	s.notifyMu.RLock()
	cfg, gen := s.notify, s.notifyGen
	s.notifyMu.RUnlock()
	if !cfg.Enabled || s.ntfyClient == nil {
		return
	}

	servers, err := s.db.ListServers()
	if err != nil {
		log.Printf("掉线检查读取节点列表失败: %v", err)
		return
	}
	threshold := time.Duration(cfg.Minutes) * time.Minute
	type downNode struct {
		id, name string
		lastSeen time.Time
	}
	var downs []downNode
	s.mu.RLock()
	for _, srv := range servers {
		st, ok := s.nodes[srv.ID]
		if !ok || now.Sub(st.LastSeen) <= threshold {
			continue
		}
		s.notifyMu.RLock()
		alertedAt, ok := s.alerted[srv.ID]
		s.notifyMu.RUnlock()
		// 已提醒记录绑定到当时的最后上报时间：节点恢复上报后时间变化，需要重新提醒。
		if !ok || alertedAt != st.LastSeen.Unix() {
			downs = append(downs, downNode{id: srv.ID, name: srv.Name, lastSeen: st.LastSeen})
		}
	}
	s.mu.RUnlock()

	for _, d := range downs {
		mins := int(now.Sub(d.lastSeen) / time.Minute)
		label := d.name
		if label == "" {
			label = d.id
		}
		if label != d.id {
			label += "（" + d.id + "）"
		}
		message := fmt.Sprintf("节点 %s 已离线 %d 分钟，最后上报时间 %s。",
			label, mins, d.lastSeen.Local().Format("2006-01-02 15:04:05"))
		if err := s.sendNtfy(cfg, "服务器掉线提醒", message); err != nil {
			log.Printf("节点 %s 掉线提醒发送失败: %v", d.id, err)
			continue
		}
		log.Printf("节点 %s 已离线 %d 分钟，已发送 ntfy 掉线提醒", d.id, mins)
		s.notifyMu.Lock()
		if s.notifyGen == gen {
			s.alerted[d.id] = d.lastSeen.Unix()
			if err := s.persistAlertedLocked(); err != nil {
				log.Printf("保存节点 %s 已提醒记录失败: %v", d.id, err)
			}
		}
		s.notifyMu.Unlock()
	}
}

// sendNtfy 通过 ntfy 的 JSON 发布接口推送消息，避免在 HTTP 头中直接携带中文标题。
func (s *Server) sendNtfy(cfg NotifyConfig, title, message string) error {
	payload, err := json.Marshal(map[string]any{
		"topic":    cfg.Topic,
		"title":    title,
		"message":  message,
		"priority": 4,
		"tags":     []string{"warning"},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, cfg.Server, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	resp, err := s.ntfyClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("ntfy 返回 %d: %s", resp.StatusCode, msg)
	}
	return nil
}

func (s *Server) handleAdminNotify(w http.ResponseWriter, r *http.Request, _ string) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.notifyConfig()
		if cfg.Server == "" {
			cfg.Server = defaultNtfyServer
		}
		if cfg.Minutes == 0 {
			cfg.Minutes = defaultOfflineMins
		}
		writeJSON(w, cfg)

	case http.MethodPost, http.MethodPut:
		var body NotifyConfig
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			httpErr(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		cfg, err := normalizeNotify(body)
		if err != nil {
			httpErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.saveNotify(cfg); err != nil {
			httpErr(w, http.StatusInternalServerError, "保存提醒配置失败")
			return
		}
		// 频道名近似密码，日志只记录是否启用与阈值。
		log.Printf("管理员更新掉线提醒配置：启用=%v，阈值=%d 分钟", cfg.Enabled, cfg.Minutes)
		writeJSON(w, cfg)

	default:
		httpErr(w, http.StatusMethodNotAllowed, "只支持 GET / POST")
	}
}
