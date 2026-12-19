package master

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"probe/web"
)

// 仅在客户端明确支持 gzip 时压缩，尊重 gzip;q=0。
func acceptsGzip(r *http.Request) bool {
	for _, line := range r.Header.Values("Accept-Encoding") {
		for _, enc := range strings.Split(line, ",") {
			name, param, ok := strings.Cut(enc, ";")
			if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
				continue
			}
			if !ok {
				return true
			}
			key, val, _ := strings.Cut(param, "=")
			q, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			return strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && q > 0 && q <= 1
		}
	}
	return false
}

// 复用一个压缩器，避免多个请求各自持有接近 1 MiB 的工作区。
// 只在内存压缩期间持锁，慢客户端写出响应时不占用锁。
var gzipMu sync.Mutex
var compressor, _ = gzip.NewWriterLevel(nil, 2)

func gzipBytes(data []byte) []byte {
	var buf bytes.Buffer
	gzipMu.Lock()
	defer gzipMu.Unlock()
	compressor.Reset(&buf)
	compressor.Write(data)
	compressor.Close()
	return buf.Bytes()
}

type asset struct {
	name, version string
	raw           []byte
	zipped        func() []byte
}

// 资源随主控二进制发布。首次访问时计算内容版本，按需压缩并复用结果。
var assets = sync.OnceValue(func() http.Handler {
	files, err := web.FS.ReadDir(".")
	if err != nil {
		panic(err)
	}
	all := make(map[string]*asset)
	var links []string
	for _, file := range files {
		name := file.Name()
		content, err := web.FS.ReadFile(name)
		if err != nil {
			panic(err)
		}
		a := &asset{name: name, raw: content}
		all["/"+name] = a
		if !strings.HasSuffix(name, ".html") {
			a.version = fmt.Sprintf("%x", sha256.Sum256(content))[:16]
			links = append(links, `="`+name+`"`, `="/`+name+"?v="+a.version+`"`)
		}
	}
	replace := strings.NewReplacer(links...)
	for _, a := range all {
		if a.version == "" {
			a.raw = []byte(replace.Replace(string(a.raw)))
		}
		if len(a.raw) < 1024 {
			continue
		}
		a.zipped = sync.OnceValue(func() []byte { return gzipBytes(a.raw) })
	}
	all["/"] = all["/index.html"]
	all["/admin"] = all["/admin.html"]
	all["/node"] = all["/node.html"]
	fallback := http.FileServer(http.FS(web.FS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := all[r.URL.Path]
		if a == nil || r.URL.Path == "/index.html" {
			fallback.ServeHTTP(w, r)
			return
		}
		// 页面每次重新检查，只有 URL 与当前内容版本匹配时才长期缓存。
		if a.version != "" && r.URL.Query().Get("v") == a.version {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		body := a.raw
		if a.zipped != nil {
			w.Header().Add("Vary", "Accept-Encoding")
			if acceptsGzip(r) && r.Header.Get("Range") == "" {
				w.Header().Set("Content-Encoding", "gzip")
				body = a.zipped()
			}
		}
		// 明确原始类型，避免在精简系统上嗅探到 gzip 字节或加载系统 MIME 表。
		switch path.Ext(a.name) {
		case ".html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		case ".js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		case ".css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		case ".svg":
			w.Header().Set("Content-Type", "image/svg+xml")
		}
		http.ServeContent(w, r, a.name, time.Time{}, bytes.NewReader(body))
	})
})
