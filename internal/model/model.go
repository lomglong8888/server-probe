// Package model 定义节点上报与主控下发的数据结构。
package model

// Host 主机基础信息。
type Host struct {
	Name   string `json:"name"`
	OS     string `json:"os"`
	Kernel string `json:"kernel"`
	Arch   string `json:"arch"`
}

// CPU CPU 使用率与负载。
type CPU struct {
	Model   string  `json:"model"`
	Cores   int     `json:"cores"`
	Percent float64 `json:"percent"`
	Load1   float64 `json:"load1"`
	Load5   float64 `json:"load5"`
	Load15  float64 `json:"load15"`
}

// Mem 内存使用情况，单位字节。
type Mem struct {
	Total     uint64  `json:"total"`
	Used      uint64  `json:"used"`
	Available uint64  `json:"available"`
	SwapTotal uint64  `json:"swap_total"`
	SwapUsed  uint64  `json:"swap_used"`
	Percent   float64 `json:"percent"`
}

// Mount 单个挂载点使用情况。
type Mount struct {
	Path    string  `json:"path"`
	FS      string  `json:"fs"`
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Percent float64 `json:"percent"`
}

// Disk 磁盘使用情况，Percent/Total/Used 取自根分区。
type Disk struct {
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Percent float64 `json:"percent"`
	Mounts  []Mount `json:"mounts"`
}

// Net 网卡流量，Bytes 为累计值，Rate 为字节/秒。
type Net struct {
	Scope       string  `json:"scope,omitempty"`       // 统计网卡集合的指纹，旧版 agent 留空
	Unavailable bool    `json:"unavailable,omitempty"` // 采集失败，累计值沿用最近一次有效读数
	LastValid   int64   `json:"last_valid,omitempty"`  // 仅缺测时由主控记录基准时间
	RxBytes     uint64  `json:"rx_bytes"`
	TxBytes     uint64  `json:"tx_bytes"`
	RxRate      float64 `json:"rx_rate"`
	TxRate      float64 `json:"tx_rate"`
}

// IO 磁盘读写，Bytes 为累计值，Rate 为字节/秒。
type IO struct {
	ReadBytes  uint64  `json:"read_bytes"`
	WriteBytes uint64  `json:"write_bytes"`
	ReadRate   float64 `json:"read_rate"`
	WriteRate  float64 `json:"write_rate"`
}

// Snapshot 节点一次上报的完整快照。
type Snapshot struct {
	ID         string  `json:"id"`
	Interval   int     `json:"interval"` // 上报间隔（秒）
	Host       Host    `json:"host"`
	CPU        CPU     `json:"cpu"`
	Mem        Mem     `json:"mem"`
	Disk       Disk    `json:"disk"`
	Net        Net     `json:"net"`
	IO         IO      `json:"io"`
	Temp       float64 `json:"temp"`
	TempSensor string  `json:"temp_sensor"` // 最高温度对应的传感器名称
	Uptime     uint64  `json:"uptime"`
	Time       int64   `json:"time"` // 主控收到的时间戳
}

// Point 历史曲线上的一个采样点。
type Point struct {
	T      int64   `json:"t"`
	CPU    float64 `json:"cpu"`
	Mem    float64 `json:"mem"`
	Disk   float64 `json:"disk"`
	Rx     float64 `json:"rx"`
	Tx     float64 `json:"tx"`
	Temp   float64 `json:"temp"`
	Hourly bool    `json:"hourly,omitempty"` // 该点含小时汇总数据
}

// DailyTraffic 单日流量累计，单位字节。
type DailyTraffic struct {
	Day string `json:"day"`
	Rx  uint64 `json:"rx"`
	Tx  uint64 `json:"tx"`
}

// MonthlyTraffic 单月流量累计，单位字节。
type MonthlyTraffic struct {
	Month string `json:"month"`
	Rx    uint64 `json:"rx"`
	Tx    uint64 `json:"tx"`
}

// Averages 最近一段时间内的平均使用率（百分比）。
type Averages struct {
	CPU  float64 `json:"cpu"`
	Mem  float64 `json:"mem"`
	Disk float64 `json:"disk"`
}

// Traffic 周期流量统计，单位字节。
type Traffic struct {
	RxToday uint64 `json:"rx_today"`
	TxToday uint64 `json:"tx_today"`
	RxMonth uint64 `json:"rx_month"`
	TxMonth uint64 `json:"tx_month"`
	RxTotal uint64 `json:"rx_total"`
	TxTotal uint64 `json:"tx_total"`
}

// NodeView 主控返回给前端的节点视图。
type NodeView struct {
	Snapshot
	Name     string   `json:"name"`
	Traffic  Traffic  `json:"traffic"`
	Avg30    Averages `json:"avg30"`
	Online   bool     `json:"online"`
	LastSeen int64    `json:"last_seen"`
}
