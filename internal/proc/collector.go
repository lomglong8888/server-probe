// Package proc 通过 /proc 与 /sys 采集 Linux 主机运行状态，不依赖任何第三方库。
package proc

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"probe/internal/model"
)

type cpuTimes struct {
	total uint64
	idle  uint64
}

type raw struct {
	at       time.Time
	cpu      cpuTimes // 仅总体占用
	net      model.Net
	ioR, ioW uint64
}

// Collector 按固定间隔采集本机状态。
type Collector struct {
	id     string
	period time.Duration
	host   model.Host
	cpuMdl string
	ifaces map[string]bool // 需要统计的网卡；nil 表示全部网卡
	prev   raw
}

// New 创建采集器，并记录基准计数器。
// ifaces 只统计指定的网卡名（支持逗号或空格分隔的多张网卡），为空表示全部网卡。
func New(id string, period time.Duration, ifaces []string) *Collector {
	if period <= 0 {
		period = 5 * time.Second
	}
	c := &Collector{id: id, period: period, ifaces: ifaceSet(ifaces)}
	c.host = model.Host{
		Name:   hostname(),
		OS:     osPrettyName(),
		Kernel: strings.TrimSpace(readFile("/proc/sys/kernel/osrelease")),
		Arch:   runtime.GOARCH,
	}
	c.cpuMdl = cpuModel()
	c.prev = readRaw(c.ifaces)
	return c
}

// ifaceSet 把网卡参数解析为集合，未指定时返回 nil（表示全部网卡）。
func ifaceSet(list []string) map[string]bool {
	set := map[string]bool{}
	for _, item := range list {
		for _, name := range strings.FieldsFunc(item, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t'
		}) {
			if name != "" {
				set[name] = true
			}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

// Ifaces 返回参与统计的网卡名（全部网卡时为空切片）。
func (c *Collector) Ifaces() []string {
	if c.ifaces == nil {
		return nil
	}
	out := make([]string, 0, len(c.ifaces))
	for name := range c.ifaces {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Collect 生成一次快照，速率与 CPU 使用率由两次采样的差值算出。
func (c *Collector) Collect() model.Snapshot {
	cur := readRaw(c.ifaces)
	elapsed := cur.at.Sub(c.prev.at).Seconds()

	s := model.Snapshot{ID: c.id, Interval: int(c.period.Seconds()), Host: c.host}
	s.Time = cur.at.Unix()

	// CPU（仅总体占用）
	s.CPU.Model = c.cpuMdl
	s.CPU.Cores = runtime.NumCPU()
	if s.CPU.Cores < 1 {
		s.CPU.Cores = 1
	}
	s.CPU.Percent = round(usage(c.prev.cpu, cur.cpu), 1)
	if f := strings.Fields(readFile("/proc/loadavg")); len(f) >= 3 {
		s.CPU.Load1, _ = strconv.ParseFloat(f[0], 64)
		s.CPU.Load5, _ = strconv.ParseFloat(f[1], 64)
		s.CPU.Load15, _ = strconv.ParseFloat(f[2], 64)
	}

	// 内存
	mi := memInfo()
	s.Mem.Total = mi["MemTotal"]
	s.Mem.Available = mi["MemAvailable"]
	s.Mem.Used = s.Mem.Total - s.Mem.Available
	s.Mem.SwapTotal = mi["SwapTotal"]
	s.Mem.SwapUsed = mi["SwapTotal"] - mi["SwapFree"]
	if s.Mem.Total > 0 {
		s.Mem.Percent = round(float64(s.Mem.Used)/float64(s.Mem.Total)*100, 1)
	}

	// 磁盘容量
	s.Disk.Mounts = readMounts()
	if len(s.Disk.Mounts) > 0 {
		root := s.Disk.Mounts[0]
		s.Disk.Total, s.Disk.Used, s.Disk.Percent = root.Total, root.Used, root.Percent
	}

	// 网络与磁盘 IO 速率
	s.Net = cur.net
	if elapsed > 0 {
		if !cur.net.Unavailable && !c.prev.net.Unavailable && cur.net.Scope == c.prev.net.Scope {
			s.Net.RxRate = round(rate(c.prev.net.RxBytes, cur.net.RxBytes, elapsed), 1)
			s.Net.TxRate = round(rate(c.prev.net.TxBytes, cur.net.TxBytes, elapsed), 1)
		}
		s.IO.ReadRate = round(rate(c.prev.ioR, cur.ioR, elapsed), 1)
		s.IO.WriteRate = round(rate(c.prev.ioW, cur.ioW, elapsed), 1)
	}
	s.IO.ReadBytes, s.IO.WriteBytes = cur.ioR, cur.ioW

	s.Uptime = readUptime()
	s.Temp, s.TempSensor = readTemp()

	c.prev = cur
	return s
}

func readRaw(ifaces map[string]bool) raw {
	r := raw{at: time.Now()}
	r.cpu = readCPU()
	r.net = parseNet(readLines("/proc/net/dev"), ifaces)
	r.ioR, r.ioW = readDiskIO()
	return r
}

func usage(a, b cpuTimes) float64 {
	dt := float64(b.total) - float64(a.total)
	if dt <= 0 {
		return 0
	}
	di := float64(b.idle) - float64(a.idle)
	if di < 0 {
		di = 0
	}
	p := (1 - di/dt) * 100
	return math.Max(0, math.Min(100, p))
}

func rate(prev, cur uint64, elapsed float64) float64 {
	if cur < prev {
		return 0
	}
	return float64(cur-prev) / elapsed
}

// readCPU 只读取 /proc/stat 的总体 cpu 行，不采集各核心占用。
func readCPU() cpuTimes {
	file, err := os.Open("/proc/stat")
	if err != nil {
		return cpuTimes{}
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 256), bufio.MaxScanTokenSize)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 8 {
			return cpuTimes{}
		}
		var t cpuTimes
		for i, v := range f[1:] {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				continue
			}
			if i == 3 || i == 4 { // idle + iowait
				t.idle += n
			}
			t.total += n
		}
		return t
	}
	return cpuTimes{}
}

// parseNet 区分合法的零计数和采集失败。指定多张网卡时，部分缺失也不能拿小计与旧总量比较。
func parseNet(lines []string, ifaces map[string]bool) model.Net {
	var n model.Net
	var names []string
	for _, line := range lines {
		name, rest, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" || name == "lo" || (ifaces != nil && !ifaces[name]) {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			return model.Net{Unavailable: true}
		}
		rx, rxErr := strconv.ParseUint(f[0], 10, 64)
		tx, txErr := strconv.ParseUint(f[8], 10, 64)
		if rxErr != nil || txErr != nil {
			return model.Net{Unavailable: true}
		}
		names = append(names, name)
		n.RxBytes += rx
		n.TxBytes += tx
	}
	if len(names) == 0 || (ifaces != nil && len(names) != len(ifaces)) {
		return model.Net{Unavailable: true}
	}
	// 网卡顺序变化不影响指纹，也无需公开接口名称。
	sort.Strings(names)
	sum := sha256.Sum256([]byte(strings.Join(names, "\x00")))
	n.Scope = hex.EncodeToString(sum[:8])
	return n
}

var diskName = regexp.MustCompile(`^(sd[a-z]+|vd[a-z]+|hd[a-z]+|nvme\d+n\d+|mmcblk\d+|md\d+)$`)

func readDiskIO() (read, write uint64) {
	for _, line := range readLines("/proc/diskstats") {
		f := strings.Fields(line)
		if len(f) < 10 || !diskName.MatchString(f[2]) {
			continue
		}
		sr, _ := strconv.ParseUint(f[5], 10, 64)
		sw, _ := strconv.ParseUint(f[9], 10, 64)
		read += sr * 512
		write += sw * 512
	}
	return
}

var fsAllow = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "vfat": true, "exfat": true, "ntfs": true, "ntfs3": true,
	"fuseblk": true, "hfsplus": true, "apfs": true, "jfs": true, "reiserfs": true, "ufs": true,
}

func readMounts() []model.Mount {
	var out []model.Mount
	seen := map[string]bool{}
	for _, line := range readLines("/proc/mounts") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		dev, fst := f[0], f[2]
		if !fsAllow[fst] || strings.HasPrefix(dev, "/dev/loop") {
			continue
		}
		mp := unescape(f[1])
		if seen[mp] {
			continue
		}
		seen[mp] = true
		var st syscall.Statfs_t
		if err := syscall.Statfs(mp, &st); err != nil {
			continue
		}
		total := st.Blocks * uint64(st.Bsize)
		free := st.Bavail * uint64(st.Bsize)
		if total < 16<<20 { // 跳过过小的伪分区
			continue
		}
		used := total - free
		out = append(out, model.Mount{
			Path:    strings.Clone(mp),
			FS:      strings.Clone(fst),
			Total:   total,
			Used:    used,
			Percent: round(float64(used)/float64(total)*100, 1),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path == "/" {
			return true
		}
		if out[j].Path == "/" {
			return false
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

func memInfo() map[string]uint64 {
	m := map[string]uint64{}
	for line := range strings.Lines(readFile("/proc/meminfo")) {
		key, rest, _ := strings.Cut(line, ":")
		switch key {
		case "MemTotal", "MemAvailable", "SwapTotal", "SwapFree":
			for field := range strings.FieldsSeq(rest) {
				if v, err := strconv.ParseUint(field, 10, 64); err == nil {
					m[key] = v * 1024
				}
				break
			}
		}
		if len(m) == 4 {
			break
		}
	}
	return m
}

func readUptime() uint64 {
	f := strings.Fields(readFile("/proc/uptime"))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return uint64(v)
}

// readTemp 返回所有 thermal zone 中的最高温度（摄氏度）及对应传感器名称。
func readTemp() (float64, string) {
	const dir = "/sys/class/thermal"
	files, _ := os.ReadDir(dir)
	var best float64
	var bestPath string
	for _, file := range files {
		if !strings.HasPrefix(file.Name(), "thermal_zone") {
			continue
		}
		p := filepath.Join(dir, file.Name(), "temp")
		v, err := strconv.ParseFloat(readSensor(p), 64)
		if err != nil {
			continue
		}
		v /= 1000
		if v > best && v < 150 {
			best = v
			bestPath = p
		}
	}
	if bestPath == "" {
		return 0, ""
	}
	return round(best, 1), readSensor(filepath.Join(filepath.Dir(bestPath), "type"))
}

// sysfs 文件标称大小通常为一页，温度和名称实际只占一行。
func readSensor(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	line, _ := bufio.NewReaderSize(f, 128).ReadString('\n')
	return strings.TrimSpace(line)
}

func cpuModel() string {
	for _, line := range readLines("/proc/cpuinfo") {
		if strings.HasPrefix(line, "model name") {
			if _, v, ok := strings.Cut(line, ":"); ok {
				return strings.Clone(strings.TrimSpace(v))
			}
		}
	}
	return runtime.GOARCH
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}

func osPrettyName() string {
	for _, line := range readLines("/etc/os-release") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`)
		}
	}
	return runtime.GOOS
}

var mountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`)

func unescape(s string) string {
	return mountEscapes.Replace(s)
}

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func readLines(path string) []string {
	return strings.Split(readFile(path), "\n")
}

func round(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}
