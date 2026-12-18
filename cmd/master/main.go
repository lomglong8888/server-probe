package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"probe/internal/master"
)

func main() {
	listen := flag.String("listen", "0.0.0.0:9100", "监听地址")
	data := flag.String("data", "data/nodes.db", "SQLite 数据文件（必填）")
	limit := flag.Int("history", 720, "内存中每个节点保留的历史点数（首页曲线）")
	retention := flag.Duration("retention", 7*24*time.Hour, "历史采样在数据库中的保留时长（详情页历史）")
	adminUser := flag.String("admin-user", "admin", "初始化时创建的管理员用户名")
	adminPass := flag.String("admin-pass", "", "初始化时创建的管理员密码，留空则首次访问 /admin 时在网页设置")
	session := flag.Duration("session", 12*time.Hour, "管理员登录有效期")
	flag.Parse()

	srv, err := master.New(master.Options{
		DatabasePath:  *data,
		HistoryLimit:  *limit,
		Retention:     *retention,
		SessionTTL:    *session,
		BootstrapUser: *adminUser,
		BootstrapPass: *adminPass,
	})
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}
	defer srv.Close()

	log.Printf("主控启动，监听 %s", *listen)
	log.Printf("监控面板 http://%s/ · 管理后台 http://%s/admin", *listen, *listen)
	if err := http.ListenAndServe(*listen, srv.Handler()); err != nil {
		log.Fatal(err)
	}
}
