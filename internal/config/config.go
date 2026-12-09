package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"time"

	"go.yaml.in/yaml/v4"
)

type Config struct {
	Server ServerConfig `yaml:"server"`
	Admin  AdminConfig  `yaml:"admin"`
	Origin OriginConfig `yaml:"origin"`
	Worker WorkerConfig `yaml:"worker"`
	Store  StoreConfig  `yaml:"store"`
	Window WindowConfig `yaml:"window"`
}

type AdminConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type ServerConfig struct {
	Addr string `yaml:"addr"` // e.g. ":8080"
	// Gateway 對外 base URL，用於改寫 MPD 中的 segment/init/license URL
	BaseURL string    `yaml:"base_url"` // e.g. "https://gateway.example.com"
	TLS     TLSConfig `yaml:"tls"`
}

type TLSConfig struct {
	// CertFile / KeyFile：提供現有憑證時使用
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// SelfSigned：啟動時自動產生自簽憑證（測試用）
	// IP 欄位指定要放入 SAN 的 IP 位址，例如 "1.2.3.4"
	SelfSigned bool   `yaml:"self_signed"`
	IP         string `yaml:"ip"`
}

type OriginConfig struct {
	// SourceURL 是 per-channel only：channel manager 會用 channel config 覆寫它
	// （見 channel.Manager.Start），所以放在 config.yaml 沒有作用，標成
	// yaml:"-" 以免誤導。
	//
	// SourceURL 是 origin 的 URL；HLS channel 放的是 playlist URL。
	SourceURL string `yaml:"-"`
	// origin 認證 header，例如 "Authorization: Bearer <token>"。每個取得影片
	// 的請求都會帶（fetch.Origin，ADR-0009），license 請求不帶。
	AuthHeader string `yaml:"auth_header"`
	AuthValue  string `yaml:"auth_value"`
	// dynamic MPD 的 refresh 間隔（static MPD 忽略）
	PollInterval time.Duration `yaml:"poll_interval"`
}

type WorkerConfig struct {
	// 每個 channel 的 fetch worker 數量
	FetchWorkers int `yaml:"fetch_workers"`
	// 分段下載失敗後的最多重試次數。名稱沿用歷史，實際上 live 與 static
	// 兩種來源的 requeue 都套用這個上限。
	MaxRetriesStatic int `yaml:"max_retries_static"`
	// 單一分段允許的最大位元組數。每個 worker 會把整個分段讀進記憶體，所以這是
	// 防止異常 origin 撐爆記憶體的上限，而不是調校參數；正常情況由回應自己的
	// Content-Length 決定。0 表示採用 fetch.DefaultMaxSegmentBytes（128 MiB）。
	// 若合法分段被擋下，log 會出現 "exceeds the size limit" 警告。
	MaxSegmentBytes int64 `yaml:"max_segment_bytes"`
	// 單一分段下載的逾時上限，涵蓋整個請求「包含讀完 body」，不是閒置逾時。
	// 也就是說一個持續在下載、只是比較慢的大分段，時間到照樣會被中斷，錯誤是
	// "context deadline exceeded ... while reading body"。
	//
	// 因此這個值要能容納「最大的分段 ÷ 最慢的可用頻寬」。高位元率來源配上較窄
	// 的上行頻寬時，預設的 30s 會不夠：20 Mbps 的 6 秒分段約 15 MB，低於 4 Mbps
	// 就必定超時。0 表示採用 fetch.DefaultSegmentTimeout（30s）。
	SegmentTimeout time.Duration `yaml:"segment_timeout"`
	// QueueSize is how many segment tasks a channel's download queue holds
	// before a live source sheds work and a finite one waits. It is not a
	// setting: tests make it small so that a producer blocks. 0 means
	// DefaultQueueSize.
	QueueSize int `yaml:"-"`
}

// DefaultQueueSize is the capacity of a channel's download queue.
const DefaultQueueSize = 4096

// CleanupMode controls when expired segment files are deleted from disk.
type CleanupMode string

const (
	CleanupDisabled CleanupMode = "disabled"  // never delete (default)
	CleanupOnExpire CleanupMode = "on_expire" // delete when segment slides out of window
)

type StoreConfig struct {
	// DataDir is the root of stored media and channel state. A segment lives at
	// {data_dir}/{channel}/periods/{period}/{type}_{as}/{rep}/{segNo}{ext}
	// (store.RepLocation).
	DataDir string      `yaml:"data_dir"`
	Cleanup CleanupMode `yaml:"cleanup"` // default: "disabled"; any other value fails Load
	// LowSpace says when the gateway reacts to little free space under
	// DataDir.
	LowSpace LowSpaceConfig `yaml:"low_space"`
	// HistoryConfig is how much of a channel's past the gateway keeps; the
	// default for every channel. Nothing reads it yet.
	HistoryConfig `yaml:",inline"`
	// KeepAllSegments is per-channel only; populated by the channel manager from
	// the channel config. Keeps every fetched segment available in live DVR,
	// which also means Cleanup is ignored: no segments are deleted.
	KeepAllSegments bool `yaml:"-"`
}

// LowSpaceConfig sets the two free-space levels of the data directory's
// filesystem. A size is an integer followed by B, KiB, MiB, GiB or TiB, or 0,
// which turns that level off; empty means the default.
type LowSpaceConfig struct {
	// Warn: below this much free space the gateway tells the operator.
	// Default "10GiB".
	Warn string `yaml:"warn"`
	// Stop: below this much free space every ingesting channel stops fetching
	// until free space is back to twice this. Default "2GiB".
	Stop string `yaml:"stop"`

	// WarnBytes and StopBytes are Warn and Stop in bytes, 0 for a level that
	// is off; Load sets them.
	WarnBytes uint64 `yaml:"-"`
	StopBytes uint64 `yaml:"-"`
}

type WindowConfig struct {
	// sliding window 深度（timeShiftBufferDepth）
	Depth time.Duration `yaml:"depth"`
	// live edge 後退量（safe edge buffer）
	SafeEdgeBuffer time.Duration `yaml:"safe_edge_buffer"`
}

func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg := &Config{}
	// An empty file is a valid config, not a parse error: a mounted but empty
	// ConfigMap or a placeholder file means "override nothing", and the
	// environment and applyDefaults still have to run. The YAML decoder reports
	// an empty document as io.EOF, which is the only error that means this.
	if err := yaml.NewDecoder(f).Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// YAML, then environment, then defaults. Defaults run last and only fill
	// values that are still empty, so an override is never clobbered.
	if err := cfg.applyEnv(); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// validate rejects values that would otherwise load as something else. A
// misspelt cleanup mode compared unequal to every mode and so meant disabled.
func (c *Config) validate() error {
	switch c.Store.Cleanup {
	case CleanupDisabled, CleanupOnExpire:
	default:
		return fmt.Errorf("store.cleanup: unknown value %q (want %q or %q)",
			c.Store.Cleanup, CleanupDisabled, CleanupOnExpire)
	}
	h, err := ParseHistory("store.", c.Store.HistoryConfig)
	if err != nil {
		return err
	}
	c.Store.HistoryConfig = h
	return c.Store.LowSpace.parse()
}

func (c *Config) applyDefaults() {
	if c.Server.Addr == "" {
		c.Server.Addr = ":8080"
	}
	if c.Admin.Username == "" {
		c.Admin.Username = "admin"
	}
	if c.Admin.Password == "" {
		c.Admin.Password = DefaultAdminPassword
	}
	if c.Worker.FetchWorkers <= 0 {
		c.Worker.FetchWorkers = 4
	}
	if c.Worker.MaxRetriesStatic <= 0 {
		c.Worker.MaxRetriesStatic = 5
	}
	if c.Worker.SegmentTimeout <= 0 {
		c.Worker.SegmentTimeout = 30 * time.Second
	}
	if c.Origin.PollInterval <= 0 {
		c.Origin.PollInterval = 2 * time.Second
	}
	if c.Window.Depth <= 0 {
		c.Window.Depth = 120 * time.Second
	}
	if c.Window.SafeEdgeBuffer <= 0 {
		c.Window.SafeEdgeBuffer = 6 * time.Second
	}
	if c.Store.DataDir == "" {
		c.Store.DataDir = "./data"
	}
	if c.Store.Cleanup == "" {
		c.Store.Cleanup = CleanupDisabled
	}
	if c.Store.History == "" {
		c.Store.History = HistoryAll
	}
	if c.Store.LowSpace.Warn == "" {
		c.Store.LowSpace.Warn = "10GiB"
	}
	if c.Store.LowSpace.Stop == "" {
		c.Store.LowSpace.Stop = "2GiB"
	}
}

// parse fills WarnBytes and StopBytes. A misspelt size is an error because it
// would otherwise have to mean either "off" or the default, and either hides
// the typo; so is a warn level that is not above the stop level, which would
// never be told apart from it.
func (l *LowSpaceConfig) parse() error {
	var err error
	if l.WarnBytes, err = parseSize(l.Warn); err != nil {
		return fmt.Errorf("store.low_space.warn: %w", err)
	}
	if l.StopBytes, err = parseSize(l.Stop); err != nil {
		return fmt.Errorf("store.low_space.stop: %w", err)
	}
	if l.WarnBytes != 0 && l.StopBytes != 0 && l.WarnBytes <= l.StopBytes {
		return fmt.Errorf("store.low_space.warn (%s) must be larger than store.low_space.stop (%s)", l.Warn, l.Stop)
	}
	return nil
}

var sizePattern = regexp.MustCompile(`^(\d+)(B|KiB|MiB|GiB|TiB)$`)

var sizeUnits = map[string]uint64{"B": 1, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}

// parseSize reads an integer followed by B, KiB, MiB, GiB or TiB, or 0.
func parseSize(s string) (uint64, error) {
	if s == "0" {
		return 0, nil
	}
	m := sizePattern.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid size %q (want an integer followed by B, KiB, MiB, GiB or TiB, such as 10GiB, or 0)", s)
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil || n > ^uint64(0)/sizeUnits[m[2]] {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return n * sizeUnits[m[2]], nil
}
