package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"probe/internal/model"
	"probe/internal/proc"
)

func main() {
	server := flag.String("server", "http://127.0.0.1:9100", "主控上报地址")
	token := flag.String("token", "", "后台为节点生成的专属密钥（必填）")
	id := flag.String("id", "", "节点 ID，默认使用主机名")
	interval := flag.Duration("interval", 5*time.Second, "采集与上报间隔")
	iface := flag.String("iface", "", "只统计指定网卡，多个用逗号分隔（如 eth0,eth1），留空统计全部网卡")
	insecure := flag.Bool("insecure", false, "忽略 TLS 证书校验")
	flag.Parse()

	if *interval < time.Second {
		*interval = time.Second
	}
	nid := strings.TrimSpace(*id)
	if nid == "" {
		nid, _ = os.Hostname()
	}
	url := strings.TrimRight(*server, "/") + "/api/report"

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: *insecure},
		},
	}

	col := proc.New(nid, *interval, strings.Split(*iface, ","))
	time.Sleep(300 * time.Millisecond) // 先积累一次基准，避免首帧数据为 0

	netScope := "全部网卡"
	if list := col.Ifaces(); len(list) > 0 {
		netScope = strings.Join(list, "、")
	}
	log.Printf("节点 %s 启动，上报至 %s，间隔 %s，统计网卡 %s", nid, url, *interval, netScope)
	var lastErr string
	for {
		snap := col.Collect()
		if err := report(client, url, *token, snap); err != nil {
			if msg := err.Error(); msg != lastErr {
				log.Printf("上报失败: %v", err)
				lastErr = msg
			}
		} else if lastErr != "" {
			log.Printf("上报已恢复")
			lastErr = ""
		}
		time.Sleep(*interval)
	}
}

func report(client *http.Client, url, token string, snap model.Snapshot) error {
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode/100 != 2 {
		msg := strings.Trim(strings.TrimSpace(string(body)), `"`)
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("主控返回 %s: %s", resp.Status, msg)
	}
	return nil
}
