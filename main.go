package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"wa-vc-bot/eltts"
	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/store"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	waLog "github.com/polymorfa/hypermeow/util/log"
	meowcaller "github.com/purpshell/meowcaller"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

const (
	prefix             = "."
	botVersion         = "v6.4.0"
	audioFrameSamples  = meowcaller.FrameSamples
	ownersFile         = "owners.txt"
	sessionsFile       = "hapgeta_sessions.json"
	tmpDir             = "tmp"
	ringTimeout        = 60 * time.Second
	searchTTL          = 30 * time.Minute
	maxReplyMediaBytes = 64 * 1024 * 1024 // 64 MB
	maxThumbBytes      = 16 * 1024 * 1024 // 16 MB
	maxListMediaItems  = 30
	maxTTSDrafts       = 20
	ttsDraftTTL        = 30 * time.Minute

	yuBaseURL      = "https://youtubeultra.com"
	yuUserAgent    = "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
	yuAcceptLang   = "id-ID,id;q=0.9,en-US;q=0.8,en;q=0.7"
	yuSearchUA     = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	yuPollInterval = 2 * time.Second
	yuPollDeadline = 60 * time.Second
	yuReqTimeout   = 20 * time.Second
)

type callMode string

const (
	modeVideo callMode = "video"
	modeAudio callMode = "audio"
)

func (m callMode) label() string {
	if m == modeAudio {
		return "Voice Call"
	}
	return "Video Call"
}

var (
	botStartedAt   = time.Now()
	mediaDir       = envOr("MEDIA_DIR", "media")
	audioPreset    = envOr("AUDIO_PRESET", "clear")
	videoFPS       = envInt("VIDEO_FPS", 30, 10, 60)
	multiCallDelay = time.Duration(envInt("MULTICALL_DELAY", 8, 3, 60)) * time.Second
	callingTimeout = time.Duration(envInt("CALLING_TIMEOUT", 5, 3, 30)) * time.Second
	// Batas default 250 karakter/teks (0 = tanpa batas lokal).
	ttsMaxChars  = envInt("TTS_MAX_CHARS", 250, 0, 100000)
	phoneCharsRe = regexp.MustCompile(`^\+?[0-9-]{8,20}$`)
	digitsRe     = regexp.MustCompile(`\D`)
	itagRe       = regexp.MustCompile(`[?&]itag=(\d+)`)
	waRevRe      = regexp.MustCompile(`client_revision["']?\s*[:=]\s*(\d+)`)
	startCode4   = []byte{0, 0, 0, 1}

	yuVideoQuality = envOr("YU_VIDEO_QUALITY", "720")
	yuAudioFormat  = envOr("YU_AUDIO_FORMAT", "m4a")

	yuValidFormats = map[string]bool{
		"mp4": true, "mp4-fast": true, "mp3": true, "m4a": true,
		"webm": true, "av1": true, "video-only": true,
	}
	yuValidQualities = map[string]bool{
		"144": true, "240": true, "360": true, "480": true,
		"720": true, "1080": true, "1440": true, "2160": true, "best": true,
	}

	ytIDRe      = regexp.MustCompile(`^[a-zA-Z0-9_-]{11}$`)
	ytPathRe    = regexp.MustCompile(`^/(?:shorts|live|embed)/([^/]+)`)
	yuHostRe    = regexp.MustCompile(`(?i)^(?:ytx\.)?youtubeultra\.com$`)
	htmlTitleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

	yuNoRedirectClient = &http.Client{
		Timeout: yuReqTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	yuMediaClient = &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("terlalu banyak redirect")
			}
			if len(via) > 0 {
				for _, h := range []string{"User-Agent", "Accept-Language", "Range"} {
					if req.Header.Get(h) == "" && via[0].Header.Get(h) != "" {
						req.Header.Set(h, via[0].Header.Get(h))
					}
				}
			}
			return nil
		},
	}

	videoExts = map[string]bool{
		".mp4": true, ".mkv": true, ".webm": true, ".mov": true,
		".avi": true, ".m4v": true, ".3gp": true, ".ts": true,
	}
	audioExts = map[string]bool{
		".mp3": true, ".m4a": true, ".aac": true, ".ogg": true,
		".opus": true, ".wav": true, ".flac": true, ".weba": true,
		".wma": true,
	}
	imageExts = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	}
)

func menuThumbPath() string {
	return filepath.Join(mediaDir, "thumb.jpg")
}

type activeSession struct {
	id        uint64
	mode      callMode
	target    string
	label     string
	startedAt time.Time
	call      *meowcaller.Call
	cancel    context.CancelFunc
	player    *meowcaller.Player
	tempFile  string
	readyCh   chan struct{}
	once      sync.Once
}

type searchEntry struct {
	items     []ytSearchItem
	updatedAt time.Time
}

type ttsDraft struct {
	id        string
	path      string
	text      string
	chars     int
	cost      int
	createdAt time.Time
}

type mediaSource struct {
	urls     []string
	tempFile string
	label    string
	ytMeta   *ytResult
	isLocal  bool
}

type Bot struct {
	wa     *whatsmeow.Client
	caller *meowcaller.Client
	tts    *eltts.Client
	sysMon *sysMonitor
	logger zerolog.Logger

	sessMu sync.Mutex

	ownersMu sync.RWMutex
	owners   map[string]bool

	dialMu sync.Mutex
	callMu sync.Mutex
	nextID uint64
	active *activeSession

	searchMu   sync.Mutex
	lastSearch map[string]searchEntry

	ttsMu     sync.Mutex
	ttsDrafts map[string]ttsDraft

	multiMu     sync.Mutex
	multiCancel context.CancelFunc
}

func main() {
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	logger := zerolog.New(zerolog.ConsoleWriter{
		Out:        os.Stdout,
		TimeFormat: "15:04:05",
	}).Level(zerolog.InfoLevel).With().Timestamp().Logger()

	for _, bin := range []string{"ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			logger.Warn().Str("bin", bin).Msg("Tool belum terdeteksi di PATH")
		}
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		logger.Fatal().Err(err).Msg("Gagal membuat folder tmp")
	}
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		logger.Fatal().Err(err).Str("dir", mediaDir).Msg("Gagal membuat folder media")
	}
	cleanOldTempFiles(logger)

	sysMon := newSysMonitor()
	st := sysMon.staticInfo()
	dyn := sysMon.dynamicInfo()

	ctx := context.Background()
	updateWAVersion(ctx, logger)
	dbLog := waLog.Zerolog(logger.Level(zerolog.WarnLevel)).Sub("db")
	container, err := sqlstore.New(ctx, "sqlite", "file:session.db?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", dbLog)
	if err != nil {
		logger.Fatal().Err(err).Msg("Gagal membuka session.db")
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		logger.Fatal().Err(err).Msg("Gagal memuat device")
	}

	wa := whatsmeow.NewClient(device, waLog.Zerolog(logger.Level(zerolog.WarnLevel)).Sub("wa"))
	wa.Store.PushName = "wa-vc-bot"

	// Wajib dibuat sebelum wa.Connect() agar handler call terpasang aman.
	caller := meowcaller.NewClient(wa, meowcaller.WithLogger(logger))
	ttsClient := eltts.NewClientFromEnv()

	bot := &Bot{
		wa:         wa,
		caller:     caller,
		tts:        ttsClient,
		sysMon:     sysMon,
		logger:     logger,
		owners:     loadOwners(),
		lastSearch: make(map[string]searchEntry),
		ttsDrafts:  make(map[string]ttsDraft),
	}

	stdinReader := bufio.NewReader(os.Stdin)
	bot.initHapgetaSessions(ctx, stdinReader)

	wa.AddEventHandler(bot.handleEvent)

	if wa.Store.ID == nil {
		fmt.Print("Masukkan nomor WA bot (contoh 62812xxx, atau ketik qr): ")
		in, _ := stdinReader.ReadString('\n')
		in = strings.TrimSpace(in)
		useQR := strings.EqualFold(in, "qr") || in == ""
		phone := normalizePhone(in)

		qrChan, err := wa.GetQRChannel(ctx)
		if err != nil {
			logger.Fatal().Err(err).Msg("Gagal membuka QR channel")
		}
		if err := wa.Connect(); err != nil {
			logger.Fatal().Err(err).Msg("Gagal connect ke WhatsApp")
		}
		paired := false
		loggedIn := false
		for evt := range qrChan {
			if evt.Event == "code" {
				if useQR || phone == "" {
					fmt.Println("\n[QR STRING] Scan dari perangkat lain:")
					fmt.Println(evt.Code)
				} else if !paired {
					paired = true
					code, err := wa.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
					if err != nil {
						logger.Error().Err(err).Msg("Gagal generate Pairing Code, fallback QR")
						fmt.Println("[QR]", evt.Code)
					} else {
						fmt.Println("\n==========================================")
						fmt.Printf("  PAIRING CODE: %s\n", code)
						fmt.Println("  WA -> Perangkat Tertaut -> Tautkan dgn nomor")
						fmt.Println("==========================================")
					}
				}
			} else {
				logger.Info().Str("event", evt.Event).Msg("Status login")
				if evt.Event == "success" {
					loggedIn = true
					break
				}
			}
		}
		if !loggedIn {
			wa.Disconnect()
			logger.Fatal().Msg("Login gagal atau dibatalkan, bot berhenti.")
		}
	} else {
		if err := wa.Connect(); err != nil {
			logger.Fatal().Err(err).Msg("Gagal connect ke WhatsApp")
		}
	}

	go bot.listenCMDSessionInput(stdinReader, logger)

	logEvt := logger.Info().
		Str("version", botVersion).
		Str("env", st.Env)
	if st.Device != "" {
		logEvt = logEvt.Str("device", st.Device)
	}
	if st.OS != "" {
		logEvt = logEvt.Str("os", st.OS)
	}
	if st.CPUModel != "" {
		logEvt = logEvt.Str("cpu", st.CPUModel)
	}
	if dyn.MemTotal > 0 {
		logEvt = logEvt.Str("ram", fmtUsageBytes(dyn.MemUsed, dyn.MemTotal))
	}
	if dyn.DiskTotal > 0 {
		logEvt = logEvt.Str("storage", fmtUsageBytes(dyn.DiskUsed, dyn.DiskTotal))
	}
	if dyn.Battery != "" {
		logEvt = logEvt.Str("battery", dyn.Battery)
	}
	logEvt.
		Str("media_dir", mediaDir).
		Str("thumb_path", menuThumbPath()).
		Str("audio_preset", audioPreset).
		Int("video_fps", videoFPS).
		Int("tts_max_chars", ttsMaxChars).
		Int("hapgeta_sessions", bot.sessionCount()).
		Msg("Bot aktif! Ketik .menu / .sysinfo di WA. CMD: 'auto', 'login email pass', atau 'token:userId'.")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	bot.stopActive(true)
	wa.Disconnect()
}

// --- Deteksi Spesifikasi Device / Host (Termux, PRoot, VPS/VM, Docker, WSL, macOS, Windows) ---

type sysStaticInfo struct {
	Env           string
	EnvDetail     string
	Device        string
	OS            string
	OSExtra       string
	SecurityPatch string
	BuildID       string
	Kernel        string
	Hostname      string
	CPUModel      string
	CPUArch       string
	CPUFreq       string
	GPU           string
	Virt          string
	StoragePath   string
	IsAndroidHost bool
	IsTermux      bool
	TermuxVersion string
}

type sysDynamicInfo struct {
	MemTotal  uint64
	MemUsed   uint64
	MemAvail  uint64
	SwapTotal uint64
	SwapUsed  uint64
	DiskTotal uint64
	DiskUsed  uint64
	DiskAvail uint64
	SysUptime time.Duration
	LoadAvg   string
	Battery   string
}

type sysMonitor struct {
	static sysStaticInfo

	batMu       sync.Mutex
	batCache    string
	batAt       time.Time
	batCooldown time.Time
}

func newSysMonitor() *sysMonitor {
	return &sysMonitor{
		static: collectStaticSpecs(),
	}
}

func (m *sysMonitor) staticInfo() sysStaticInfo {
	return m.static
}

func (m *sysMonitor) dynamicInfo() sysDynamicInfo {
	bat := m.readBatteryCached()
	return collectDynamicSpecs(m.static, bat)
}

func (m *sysMonitor) readBatteryCached() string {
	m.batMu.Lock()
	defer m.batMu.Unlock()

	if m.batCache != "" && time.Since(m.batAt) < 60*time.Second {
		return m.batCache
	}
	if bat := readSysfsBattery(); bat != "" {
		m.batCache = bat
		m.batAt = time.Now()
		return bat
	}
	if time.Now().Before(m.batCooldown) {
		return m.batCache
	}
	if m.static.IsTermux || m.static.IsAndroidHost {
		if bat, ok := readTermuxBattery(); ok {
			m.batCache = bat
			m.batAt = time.Now()
			return bat
		}
		m.batCooldown = time.Now().Add(10 * time.Minute)
	} else if runtime.GOOS == "darwin" {
		if bat, ok := readDarwinBattery(); ok {
			m.batCache = bat
			m.batAt = time.Now()
			return bat
		}
		m.batCooldown = time.Now().Add(10 * time.Minute)
	}
	return m.batCache
}

func collectStaticSpecs() sysStaticInfo {
	s := sysStaticInfo{
		CPUArch:     fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		StoragePath: ".",
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		s.StoragePath = wd
	}
	if hn, err := os.Hostname(); err == nil {
		s.Hostname = strings.TrimSpace(hn)
	}

	s.TermuxVersion = strings.TrimSpace(os.Getenv("TERMUX_VERSION"))
	prefixEnv := strings.ToLower(os.Getenv("PREFIX"))
	if s.TermuxVersion != "" || strings.Contains(prefixEnv, "com.termux") {
		s.IsTermux = true
	}

	switch runtime.GOOS {
	case "windows":
		collectStaticWindows(&s)
	case "darwin":
		collectStaticDarwin(&s)
	default:
		collectStaticUnix(&s)
	}

	return s
}

func collectStaticUnix(s *sysStaticInfo) {
	// Kernel release
	s.Kernel = firstNonEmpty(readFirstLine("/proc/sys/kernel/osrelease"), "")
	if s.Kernel == "" {
		if out, err := runQuickCmd(1500*time.Millisecond, "uname", "-r"); err == nil {
			s.Kernel = out
		}
	}
	procVer := strings.ToLower(readFirstLine("/proc/version"))

	// Cek properti Android (bekerja di Termux maupun sebagian PRoot Linux di Android).
	getpropBin := findGetpropBin()
	props := loadAndroidProps(getpropBin)
	if runtime.GOOS == "android" || len(props) > 0 || strings.Contains(procVer, "android") || strings.Contains(strings.ToLower(s.Kernel), "android") {
		s.IsAndroidHost = true
	}

	isPRoot := os.Getenv("PROOT_TMP_DIR") != "" || os.Getenv("PROOT_L2S_DIR") != ""
	isDocker := fileExists("/.dockerenv") || fileExists("/run/.containerenv")
	if !isDocker {
		if data, err := os.ReadFile("/proc/1/cgroup"); err == nil {
			cg := strings.ToLower(string(data))
			if strings.Contains(cg, "docker") || strings.Contains(cg, "containerd") ||
				strings.Contains(cg, "kubepods") || strings.Contains(cg, "lxc") ||
				strings.Contains(cg, "podman") {
				isDocker = true
			}
		}
	}
	isWSL := os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" ||
		strings.Contains(strings.ToLower(s.Kernel), "microsoft") || strings.Contains(procVer, "microsoft")

	osRel := readOSRelease()
	linuxDistro := firstNonEmpty(osRel["PRETTY_NAME"], strings.TrimSpace(osRel["NAME"]+" "+osRel["VERSION_ID"]))

	// Tentukan jenis environment
	switch {
	case s.IsTermux && runtime.GOOS == "android":
		s.Env = "Termux (Android)"
		if s.TermuxVersion != "" {
			s.EnvDetail = "Termux " + s.TermuxVersion
		}
	case (isPRoot || (s.IsAndroidHost && runtime.GOOS == "linux")):
		s.Env = "PRoot Linux (Android)"
		if s.TermuxVersion != "" {
			s.EnvDetail = "Termux " + s.TermuxVersion
		}
		if linuxDistro != "" {
			s.OSExtra = "Guest: " + linuxDistro
		}
	case s.IsAndroidHost:
		s.Env = "Android"
	case isWSL:
		s.Env = "WSL (Windows)"
		if d := strings.TrimSpace(os.Getenv("WSL_DISTRO_NAME")); d != "" {
			s.EnvDetail = d
		}
		s.Virt = "WSL"
	case isDocker:
		s.Env = "Docker / Container"
		s.Virt = "Container"
	default:
		s.Virt = detectLinuxVirt(s.Kernel)
		if s.Virt != "" {
			s.Env = fmt.Sprintf("VPS / VM (%s)", s.Virt)
		} else {
			s.Env = "Linux (Baremetal / Dedicated)"
		}
	}

	// Info OS & Device
	if s.IsAndroidHost && len(props) > 0 {
		rel := firstNonEmpty(props["ro.build.version.release"], props["ro.system.build.version.release"])
		sdk := firstNonEmpty(props["ro.build.version.sdk"], props["ro.system.build.version.sdk"])
		if rel != "" && sdk != "" {
			s.OS = fmt.Sprintf("Android %s (API %s)", rel, sdk)
		} else if rel != "" {
			s.OS = "Android " + rel
		} else {
			s.OS = firstNonEmpty(linuxDistro, "Android")
		}
		s.SecurityPatch = props["ro.build.version.security_patch"]
		s.BuildID = firstNonEmpty(props["ro.build.id"], props["ro.build.display.id"])
		if rom := formatAndroidROM(props); rom != "" {
			if s.OSExtra != "" {
				s.OSExtra = rom + " • " + s.OSExtra
			} else {
				s.OSExtra = rom
			}
		}
		s.Device = formatAndroidDevice(props)
		if abi := props["ro.product.cpu.abi"]; abi != "" {
			s.CPUArch = fmt.Sprintf("%s/%s (%s)", runtime.GOOS, runtime.GOARCH, abi)
		}
		s.CPUModel = formatAndroidSoC(props)
		s.GPU = readAndroidGPU(props)
	} else {
		s.OS = firstNonEmpty(linuxDistro, "Linux ("+runtime.GOARCH+")")
		s.Device = readLinuxDeviceModel()
	}

	// Fallback CPU & Freq dari /proc/cpuinfo, sysfs, atau lscpu
	procModel, procFreq := readLinuxCPUModelAndFreq()
	if s.CPUModel == "" {
		s.CPUModel = procModel
	}
	if s.CPUModel == "" {
		s.CPUModel = readLscpuField("Model name")
	}
	s.CPUFreq = readMaxCPUFreq()
	if s.CPUFreq == "" {
		s.CPUFreq = procFreq
	}
	if s.CPUFreq == "" {
		if mhzStr := readLscpuField("CPU max MHz"); mhzStr != "" {
			if mhz, err := strconv.ParseFloat(mhzStr, 64); err == nil && mhz > 0 {
				if mhz >= 1000 {
					s.CPUFreq = fmt.Sprintf("%.2f GHz", mhz/1000)
				} else {
					s.CPUFreq = fmt.Sprintf("%.0f MHz", mhz)
				}
			}
		}
	}
}

func collectStaticDarwin(s *sysStaticInfo) {
	s.Env = "macOS"
	pName, _ := runQuickCmd(1500*time.Millisecond, "sw_vers", "-productName")
	pVer, _ := runQuickCmd(1500*time.Millisecond, "sw_vers", "-productVersion")
	pBuild, _ := runQuickCmd(1500*time.Millisecond, "sw_vers", "-buildVersion")
	s.OS = strings.TrimSpace(pName + " " + pVer)
	if pBuild != "" {
		s.BuildID = pBuild
	}
	if model, err := runQuickCmd(1500*time.Millisecond, "sysctl", "-n", "hw.model"); err == nil {
		s.Device = model
	}
	if cpu, err := runQuickCmd(1500*time.Millisecond, "sysctl", "-n", "machdep.cpu.brand_string"); err == nil {
		s.CPUModel = cpu
	}
	if k, err := runQuickCmd(1500*time.Millisecond, "uname", "-r"); err == nil {
		s.Kernel = k
	}
}

func collectStaticWindows(s *sysStaticInfo) {
	s.Env = "Windows"
	ps := `$os=Get-CimInstance Win32_OperatingSystem; $cs=Get-CimInstance Win32_ComputerSystem; $cpu=Get-CimInstance Win32_Processor | Select-Object -First 1; @{os=$os.Caption;ver=$os.Version;vendor=$cs.Manufacturer;model=$cs.Model;cpu=$cpu.Name;mhz=$cpu.MaxClockSpeed} | ConvertTo-Json -Compress`
	out, err := runQuickCmd(4*time.Second, "powershell", "-NoProfile", "-Command", ps)
	if err != nil || out == "" {
		s.OS = "Windows (" + runtime.GOARCH + ")"
		return
	}
	var w struct {
		OS     string  `json:"os"`
		Ver    string  `json:"ver"`
		Vendor string  `json:"vendor"`
		Model  string  `json:"model"`
		CPU    string  `json:"cpu"`
		MHz    float64 `json:"mhz"`
	}
	if json.Unmarshal([]byte(out), &w) != nil {
		s.OS = "Windows (" + runtime.GOARCH + ")"
		return
	}
	s.OS = strings.TrimSpace(w.OS)
	s.Kernel = strings.TrimSpace(w.Ver)
	var devParts []string
	if v := strings.TrimSpace(w.Vendor); v != "" && !isPlaceholderDMI(v) {
		devParts = append(devParts, v)
	}
	if m := strings.TrimSpace(w.Model); m != "" && !isPlaceholderDMI(m) {
		devParts = append(devParts, m)
	}
	s.Device = strings.Join(devParts, " ")
	s.CPUModel = strings.TrimSpace(w.CPU)
	if w.MHz > 0 {
		if w.MHz >= 1000 {
			s.CPUFreq = fmt.Sprintf("%.2f GHz", w.MHz/1000)
		} else {
			s.CPUFreq = fmt.Sprintf("%.0f MHz", w.MHz)
		}
	}
}

func collectDynamicSpecs(s sysStaticInfo, bat string) sysDynamicInfo {
	var d sysDynamicInfo
	d.Battery = bat

	switch runtime.GOOS {
	case "windows":
		collectDynamicWindows(&d)
	case "darwin":
		d.MemTotal, d.MemUsed, d.MemAvail = readDarwinMemInfo()
		d.DiskTotal, d.DiskUsed, d.DiskAvail = readDiskUsage(s.StoragePath)
		if up, err := runQuickCmd(1500*time.Millisecond, "sysctl", "-n", "kern.boottime"); err == nil {
			if idx := strings.Index(up, "sec = "); idx >= 0 {
				rest := up[idx+6:]
				if comma := strings.IndexByte(rest, ','); comma > 0 {
					if sec, err := strconv.ParseInt(strings.TrimSpace(rest[:comma]), 10, 64); err == nil && sec > 0 {
						d.SysUptime = time.Since(time.Unix(sec, 0))
					}
				}
			}
		}
	default:
		d.MemTotal, d.MemUsed, d.MemAvail, d.SwapTotal, d.SwapUsed = readLinuxMemInfo()
		d.DiskTotal, d.DiskUsed, d.DiskAvail = readDiskUsage(s.StoragePath)
		d.SysUptime = readLinuxUptime()
		d.LoadAvg = readLinuxLoadAvg()
	}

	return d
}

func collectDynamicWindows(d *sysDynamicInfo) {
	ps := `$os=Get-CimInstance Win32_OperatingSystem; $drv=(Get-Item '.').PSDrive.Name; $dr=Get-PSDrive -Name $drv; @{mem_total=([uint64]$os.TotalVisibleMemorySize*1024);mem_free=([uint64]$os.FreePhysicalMemory*1024);disk_used=[uint64]$dr.Used;disk_free=[uint64]$dr.Free;boot=$os.LastBootUpTime.ToUniversalTime().ToString('o')} | ConvertTo-Json -Compress`
	out, err := runQuickCmd(4*time.Second, "powershell", "-NoProfile", "-Command", ps)
	if err != nil || out == "" {
		return
	}
	var w struct {
		MemTotal uint64 `json:"mem_total"`
		MemFree  uint64 `json:"mem_free"`
		DiskUsed uint64 `json:"disk_used"`
		DiskFree uint64 `json:"disk_free"`
		Boot     string `json:"boot"`
	}
	if json.Unmarshal([]byte(out), &w) != nil {
		return
	}
	d.MemTotal = w.MemTotal
	d.MemAvail = w.MemFree
	if w.MemTotal >= w.MemFree {
		d.MemUsed = w.MemTotal - w.MemFree
	}
	d.DiskUsed = w.DiskUsed
	d.DiskAvail = w.DiskFree
	d.DiskTotal = w.DiskUsed + w.DiskFree
	if bt, err := time.Parse(time.RFC3339Nano, w.Boot); err == nil {
		d.SysUptime = time.Since(bt)
	}
}

func runQuickCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func findGetpropBin() string {
	if p, err := exec.LookPath("getprop"); err == nil {
		return p
	}
	for _, p := range []string{"/system/bin/getprop", "/system/xbin/getprop"} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func loadAndroidProps(bin string) map[string]string {
	props := make(map[string]string)
	if bin == "" {
		return props
	}
	out, err := runQuickCmd(2*time.Second, bin)
	if err != nil || out == "" {
		return props
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		idx := strings.Index(line, "]: [")
		if idx < 0 || !strings.HasSuffix(line, "]") {
			continue
		}
		k := strings.TrimSpace(line[1:idx])
		v := strings.TrimSpace(line[idx+4 : len(line)-1])
		if k != "" && v != "" {
			props[k] = v
		}
	}
	return props
}

func formatAndroidDevice(props map[string]string) string {
	brand := firstNonEmpty(props["ro.product.brand"], props["ro.product.manufacturer"])
	if brand != "" && brand == strings.ToLower(brand) {
		brand = capitalizeFirst(brand)
	}
	market := firstNonEmpty(
		props["ro.product.marketname"],
		props["ro.product.vendor.marketname"],
		props["ro.product.odm.marketname"],
		props["ro.config.marketing_name"],
	)
	model := strings.TrimSpace(props["ro.product.model"])
	codename := strings.TrimSpace(props["ro.product.device"])

	name := firstNonEmpty(market, model)
	if brand != "" && name != "" && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(brand)) {
		name = brand + " " + name
	} else if name == "" {
		name = brand
	}
	if model != "" && market != "" && !strings.EqualFold(market, model) && !strings.Contains(strings.ToLower(name), strings.ToLower(model)) {
		name += " (" + model + ")"
	}
	if codename != "" && !strings.EqualFold(codename, model) && !strings.EqualFold(codename, market) {
		name += " [" + codename + "]"
	}
	return strings.TrimSpace(name)
}

func formatAndroidROM(props map[string]string) string {
	if v := props["ro.mi.os.version.name"]; v != "" {
		if strings.Contains(strings.ToLower(v), "os") {
			return v
		}
		return "HyperOS " + v
	}
	if v := props["ro.miui.ui.version.name"]; v != "" {
		return "MIUI " + v
	}
	if v := props["ro.build.version.oneui"]; v != "" {
		return formatOneUIVersion(v)
	}
	if v := firstNonEmpty(props["ro.build.version.oplusrom"], props["ro.build.version.opporom"]); v != "" {
		return "ColorOS/OxygenOS " + v
	}
	if v := firstNonEmpty(props["ro.vivo.os.build.display.id"], props["ro.vivo.os.version"]); v != "" {
		return "OriginOS/FuntouchOS " + v
	}
	if v := props["ro.build.version.emui"]; v != "" {
		return v
	}
	if v := firstNonEmpty(props["ro.lineage.version"], props["ro.rom.version"]); v != "" {
		return v
	}
	return ""
}

func formatOneUIVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 10000 {
		major := n / 10000
		minor := (n % 10000) / 100
		patch := n % 100
		if patch > 0 {
			return fmt.Sprintf("One UI %d.%d.%d", major, minor, patch)
		}
		return fmt.Sprintf("One UI %d.%d", major, minor)
	}
	return "One UI " + s
}

func formatAndroidSoC(props map[string]string) string {
	mfg := strings.TrimSpace(props["ro.soc.manufacturer"])
	model := strings.TrimSpace(props["ro.soc.model"])
	plat := strings.TrimSpace(props["ro.board.platform"])
	hw := firstNonEmpty(props["ro.hardware.chipname"], props["ro.chipname"], props["ro.hardware"])

	if model != "" {
		out := model
		if mfg != "" && !strings.HasPrefix(strings.ToLower(out), strings.ToLower(mfg)) {
			out = mfg + " " + out
		}
		if plat != "" && !strings.EqualFold(plat, model) && !strings.Contains(strings.ToLower(out), strings.ToLower(plat)) {
			out += " (" + plat + ")"
		}
		return out
	}
	if hw != "" && plat != "" && !strings.EqualFold(hw, plat) {
		return hw + " (" + plat + ")"
	}
	return firstNonEmpty(hw, plat)
}

func readAndroidGPU(props map[string]string) string {
	for _, p := range []string{
		"/sys/class/kgsl/kgsl-3d0/gpu_model",
		"/sys/kernel/gpu/gpu_model",
	} {
		if v := readFirstLine(p); v != "" {
			return v
		}
	}
	if egl := props["ro.hardware.egl"]; egl != "" {
		return capitalizeFirst(egl)
	}
	return ""
}

func readLinuxDeviceModel() string {
	if dt := readFirstLine("/proc/device-tree/model"); dt != "" && !isPlaceholderDMI(dt) {
		return dt
	}
	vendor := readFirstLine("/sys/class/dmi/id/sys_vendor")
	product := readFirstLine("/sys/class/dmi/id/product_name")
	if isPlaceholderDMI(vendor) {
		vendor = ""
	}
	if isPlaceholderDMI(product) {
		product = ""
	}
	if vendor == "" && product == "" {
		bVendor := readFirstLine("/sys/class/dmi/id/board_vendor")
		bName := readFirstLine("/sys/class/dmi/id/board_name")
		if !isPlaceholderDMI(bVendor) {
			vendor = bVendor
		}
		if !isPlaceholderDMI(bName) {
			product = bName
		}
	}
	if vendor != "" && product != "" && !strings.HasPrefix(strings.ToLower(product), strings.ToLower(vendor)) {
		return vendor + " " + product
	}
	return firstNonEmpty(product, vendor)
}

func detectLinuxVirt(kernel string) string {
	if bin, err := exec.LookPath("systemd-detect-virt"); err == nil {
		if out, err := runQuickCmd(1500*time.Millisecond, bin); err == nil {
			v := strings.ToLower(strings.TrimSpace(out))
			if v != "" && v != "none" {
				return strings.ToUpper(v)
			}
		}
	}
	combined := strings.ToLower(strings.Join([]string{
		readFirstLine("/sys/class/dmi/id/sys_vendor"),
		readFirstLine("/sys/class/dmi/id/product_name"),
		readFirstLine("/sys/class/dmi/id/bios_vendor"),
		readFirstLine("/sys/class/dmi/id/board_vendor"),
		kernel,
	}, " "))

	checks := []struct {
		match string
		label string
	}{
		{"digitalocean", "DigitalOcean"},
		{"vultr", "Vultr"},
		{"linode", "Linode"},
		{"hetzner", "Hetzner"},
		{"contabo", "Contabo"},
		{"amazon ec2", "AWS EC2"},
		{"google compute", "GCP"},
		{"oracle", "Oracle Cloud"},
		{"alibaba", "Alibaba Cloud"},
		{"openstack", "OpenStack"},
		{"proxmox", "Proxmox"},
		{"kvm", "KVM"},
		{"qemu", "QEMU"},
		{"vmware", "VMware"},
		{"virtualbox", "VirtualBox"},
		{"innotek", "VirtualBox"},
		{"xen", "Xen"},
		{"hyper-v", "Hyper-V"},
		{"bhyve", "bhyve"},
		{"parallels", "Parallels"},
		{"openvz", "OpenVZ"},
		{"virtuozzo", "Virtuozzo"},
		{"bochs", "Bochs"},
	}
	for _, c := range checks {
		if strings.Contains(combined, c.match) {
			return c.label
		}
	}
	return ""
}

func readLinuxCPUModelAndFreq() (model, freq string) {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return "", ""
	}
	var maxMHz float64
	var hardware string
	for _, line := range strings.Split(string(data), "\n") {
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(line[:idx]))
		v := strings.TrimSpace(line[idx+1:])
		if v == "" {
			continue
		}
		switch k {
		case "model name", "processor", "cpu model", "model":
			if model == "" && !isNumericOnly(v) {
				model = v
			}
		case "hardware":
			if hardware == "" {
				hardware = v
			}
		case "cpu mhz":
			if mhz, err := strconv.ParseFloat(v, 64); err == nil && mhz > maxMHz {
				maxMHz = mhz
			}
		}
	}
	if model == "" {
		model = hardware
	}
	if maxMHz > 0 {
		if maxMHz >= 1000 {
			freq = fmt.Sprintf("%.2f GHz", maxMHz/1000)
		} else {
			freq = fmt.Sprintf("%.0f MHz", maxMHz)
		}
	}
	return model, freq
}

func isNumericOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func readMaxCPUFreq() string {
	paths, err := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/cpufreq/cpuinfo_max_freq")
	if err != nil || len(paths) == 0 {
		return ""
	}
	var maxKHz uint64
	for _, p := range paths {
		raw := readFirstLine(p)
		if raw == "" {
			continue
		}
		if v, err := strconv.ParseUint(raw, 10, 64); err == nil && v > maxKHz {
			maxKHz = v
		}
	}
	if maxKHz == 0 {
		return ""
	}
	if maxKHz >= 1_000_000 {
		return fmt.Sprintf("%.2f GHz", float64(maxKHz)/1_000_000)
	}
	return fmt.Sprintf("%.0f MHz", float64(maxKHz)/1_000)
}

func readLscpuField(field string) string {
	bin, err := exec.LookPath("lscpu")
	if err != nil {
		return ""
	}
	out, err := runQuickCmd(2*time.Second, bin)
	if err != nil || out == "" {
		return ""
	}
	target := strings.ToLower(field)
	for _, line := range strings.Split(out, "\n") {
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		if strings.ToLower(strings.TrimSpace(line[:idx])) == target {
			return strings.TrimSpace(line[idx+1:])
		}
	}
	return ""
}

func readOSRelease() map[string]string {
	m := make(map[string]string)
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx < 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.Trim(strings.TrimSpace(line[idx+1:]), `"'`)
		if k != "" && v != "" {
			m[k] = v
		}
	}
	return m
}

func readLinuxMemInfo() (memTotal, memUsed, memAvail, swapTotal, swapUsed uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, 0, 0, 0
	}
	var memFree, buffers, cached, sReclaimable, shmem, swapFree uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		bytesVal := val * 1024
		switch strings.TrimSuffix(fields[0], ":") {
		case "MemTotal":
			memTotal = bytesVal
		case "MemAvailable":
			memAvail = bytesVal
		case "MemFree":
			memFree = bytesVal
		case "Buffers":
			buffers = bytesVal
		case "Cached":
			cached = bytesVal
		case "SReclaimable":
			sReclaimable = bytesVal
		case "Shmem":
			shmem = bytesVal
		case "SwapTotal":
			swapTotal = bytesVal
		case "SwapFree":
			swapFree = bytesVal
		}
	}
	if memTotal > 0 {
		if memAvail > 0 && memAvail <= memTotal {
			memUsed = memTotal - memAvail
		} else {
			reclaimable := memFree + buffers + cached + sReclaimable
			if shmem < reclaimable {
				reclaimable -= shmem
			} else {
				reclaimable = memFree
			}
			if reclaimable > memTotal {
				reclaimable = memTotal
			}
			memAvail = reclaimable
			memUsed = memTotal - reclaimable
		}
	}
	if swapTotal > 0 && swapFree <= swapTotal {
		swapUsed = swapTotal - swapFree
	}
	return
}

func readDarwinMemInfo() (memTotal, memUsed, memAvail uint64) {
	if out, err := runQuickCmd(1500*time.Millisecond, "sysctl", "-n", "hw.memsize"); err == nil {
		memTotal, _ = strconv.ParseUint(strings.TrimSpace(out), 10, 64)
	}
	if memTotal == 0 {
		return 0, 0, 0
	}
	out, err := runQuickCmd(1500*time.Millisecond, "vm_stat")
	if err != nil || out == "" {
		return memTotal, 0, 0
	}
	var pageSize uint64 = 4096
	var active, wired, compressed uint64
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "page size of ") {
			fields := strings.Fields(line)
			for i, f := range fields {
				if f == "of" && i+1 < len(fields) {
					if ps, err := strconv.ParseUint(fields[i+1], 10, 64); err == nil && ps > 0 {
						pageSize = ps
					}
					break
				}
			}
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		vStr := strings.TrimSuffix(strings.TrimSpace(line[idx+1:]), ".")
		v, err := strconv.ParseUint(vStr, 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "Pages active":
			active = v
		case "Pages wired down":
			wired = v
		case "Pages occupied by compressor":
			compressed = v
		}
	}
	used := (active + wired + compressed) * pageSize
	if used > memTotal {
		used = memTotal
	}
	return memTotal, used, memTotal - used
}

func readDiskUsage(path string) (total, used, avail uint64) {
	if path == "" {
		path = "."
	}
	out, err := runQuickCmd(2*time.Second, "df", "-kP", path)
	if err != nil || out == "" {
		out, err = runQuickCmd(2*time.Second, "df", "-k", path)
		if err != nil || out == "" {
			return 0, 0, 0
		}
	}
	return parseDFOutput(out)
}

func parseDFOutput(out string) (total, used, avail uint64) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return 0, 0, 0
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	fields := strings.Fields(last)
	var idx int
	if len(fields) >= 6 {
		idx = 1
	} else if len(fields) == 5 && isNumericOnly(fields[0]) {
		idx = 0
	} else {
		return 0, 0, 0
	}
	t, err1 := strconv.ParseUint(fields[idx], 10, 64)
	u, err2 := strconv.ParseUint(fields[idx+1], 10, 64)
	a, err3 := strconv.ParseUint(fields[idx+2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0
	}
	return t * 1024, u * 1024, a * 1024
}

func readLinuxUptime() time.Duration {
	raw := readFirstLine("/proc/uptime")
	if raw == "" {
		return 0
	}
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0
	}
	sec, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || sec <= 0 {
		return 0
	}
	return time.Duration(sec) * time.Second
}

func readLinuxLoadAvg() string {
	raw := readFirstLine("/proc/loadavg")
	if raw == "" {
		return ""
	}
	fields := strings.Fields(raw)
	if len(fields) < 3 {
		return ""
	}
	return strings.Join(fields[:3], ", ")
}

func readSysfsBattery() string {
	entries, err := os.ReadDir("/sys/class/power_supply")
	if err != nil {
		return ""
	}
	preferred := []string{"battery", "BAT0", "BAT1", "BAT", "BATT"}
	var candidates []string
	for _, p := range preferred {
		if fileExists(filepath.Join("/sys/class/power_supply", p, "capacity")) {
			candidates = append(candidates, p)
		}
	}
	for _, e := range entries {
		name := e.Name()
		dir := filepath.Join("/sys/class/power_supply", name)
		if !fileExists(filepath.Join(dir, "capacity")) {
			continue
		}
		typ := strings.ToLower(readFirstLine(filepath.Join(dir, "type")))
		scope := strings.ToLower(readFirstLine(filepath.Join(dir, "scope")))
		if (typ == "" || typ == "battery") && scope != "device" {
			candidates = append(candidates, name)
		}
	}
	for _, name := range candidates {
		dir := filepath.Join("/sys/class/power_supply", name)
		capStr := readFirstLine(filepath.Join(dir, "capacity"))
		if capStr == "" {
			continue
		}
		var extras []string
		if st := readFirstLine(filepath.Join(dir, "status")); st != "" && !strings.EqualFold(st, "unknown") {
			extras = append(extras, st)
		}
		if tRaw := readFirstLine(filepath.Join(dir, "temp")); tRaw != "" {
			if tv, err := strconv.ParseFloat(tRaw, 64); err == nil && tv > 0 {
				if tv > 1000 {
					tv /= 1000
				} else if tv > 100 {
					tv /= 10
				}
				extras = append(extras, fmt.Sprintf("%.1f°C", tv))
			}
		}
		if len(extras) > 0 {
			return fmt.Sprintf("%s%% (%s)", capStr, strings.Join(extras, ", "))
		}
		return capStr + "%"
	}
	return ""
}

func readTermuxBattery() (string, bool) {
	bin, err := exec.LookPath("termux-battery-status")
	if err != nil || bin == "" {
		return "", false
	}
	out, err := runQuickCmd(1500*time.Millisecond, bin)
	if err != nil || out == "" {
		return "", false
	}
	var b struct {
		Percentage  *int     `json:"percentage"`
		Status      string   `json:"status"`
		Temperature *float64 `json:"temperature"`
	}
	if err := json.Unmarshal([]byte(out), &b); err != nil || b.Percentage == nil {
		return "", false
	}
	var extras []string
	if st := strings.TrimSpace(b.Status); st != "" {
		extras = append(extras, capitalizeFirst(strings.ReplaceAll(strings.ToLower(st), "_", " ")))
	}
	if b.Temperature != nil && *b.Temperature > 0 {
		extras = append(extras, fmt.Sprintf("%.1f°C", *b.Temperature))
	}
	if len(extras) > 0 {
		return fmt.Sprintf("%d%% (%s)", *b.Percentage, strings.Join(extras, ", ")), true
	}
	return fmt.Sprintf("%d%%", *b.Percentage), true
}

func readDarwinBattery() (string, bool) {
	out, err := runQuickCmd(1500*time.Millisecond, "pmset", "-g", "batt")
	if err != nil || out == "" {
		return "", false
	}
	re := regexp.MustCompile(`(\d+%);\s*([^;]+)`)
	if m := re.FindStringSubmatch(out); len(m) >= 3 {
		return fmt.Sprintf("%s (%s)", m[1], capitalizeFirst(strings.TrimSpace(m[2]))), true
	}
	return "", false
}

func readFirstLine(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := strings.ReplaceAll(string(data), "\x00", "")
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isPlaceholderDMI(s string) bool {
	l := strings.ToLower(strings.TrimSpace(s))
	switch l {
	case "", "none", "unknown", "default string", "o.e.m.", "to be filled by o.e.m.",
		"system product name", "system manufacturer", "not specified":
		return true
	}
	return false
}

func capitalizeFirst(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size == 0 {
		return s
	}
	return strings.ToUpper(string(r)) + s[size:]
}

func fmtLongDuration(d time.Duration) string {
	if d <= 0 {
		return "0:00"
	}
	total := int64(d.Seconds())
	days := total / 86400
	hours := (total % 86400) / 3600
	mins := (total % 3600) / 60
	secs := total % 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, mins)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm %ds", hours, mins, secs)
	}
	return fmt.Sprintf("%d:%02d", mins, secs)
}

func fmtUsageBytes(used, total uint64) string {
	if total == 0 {
		return ""
	}
	pct := float64(used) * 100 / float64(total)
	return fmt.Sprintf("%s / %s (%.0f%%)", formatBytes(used), formatBytes(total), pct)
}

func (b *Bot) formatSysSpecLines(compact bool) []string {
	st := b.sysMon.staticInfo()
	dyn := b.sysMon.dynamicInfo()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	var lines []string

	envLine := fmt.Sprintf("• Env: `%s`", st.Env)
	if st.EnvDetail != "" {
		envLine += fmt.Sprintf(" • `%s`", st.EnvDetail)
	} else if st.Hostname != "" && !st.IsTermux && !st.IsAndroidHost {
		envLine += fmt.Sprintf(" • Host: `%s`", st.Hostname)
	}
	lines = append(lines, envLine)

	if st.Device != "" {
		lines = append(lines, fmt.Sprintf("• Device: `%s`", st.Device))
	}
	if st.OS != "" {
		osLine := fmt.Sprintf("• OS: `%s`", st.OS)
		if st.OSExtra != "" {
			osLine += fmt.Sprintf(" • `%s`", st.OSExtra)
		}
		lines = append(lines, osLine)
	}
	if !compact && st.SecurityPatch != "" {
		lines = append(lines, fmt.Sprintf("• Security Patch: `%s`", st.SecurityPatch))
	}
	if !compact && st.BuildID != "" {
		lines = append(lines, fmt.Sprintf("• Build ID: `%s`", st.BuildID))
	}
	if st.Kernel != "" {
		lines = append(lines, fmt.Sprintf("• Kernel: `%s`", st.Kernel))
	}
	if !compact && st.Hostname != "" && (st.IsTermux || st.IsAndroidHost) {
		lines = append(lines, fmt.Sprintf("• Hostname: `%s`", st.Hostname))
	}

	cpuDetail := fmt.Sprintf("%d cores", runtime.NumCPU())
	if st.CPUFreq != "" {
		cpuDetail += ", " + st.CPUFreq
	}
	if st.CPUModel != "" {
		lines = append(lines, fmt.Sprintf("• CPU: `%s` (%s)", st.CPUModel, cpuDetail))
	} else {
		lines = append(lines, fmt.Sprintf("• CPU: `%s`", cpuDetail))
	}
	if st.GPU != "" {
		lines = append(lines, fmt.Sprintf("• GPU: `%s`", st.GPU))
	}
	lines = append(lines, fmt.Sprintf("• Arch: `%s`", st.CPUArch))

	if dyn.MemTotal > 0 {
		if compact {
			lines = append(lines, fmt.Sprintf("• RAM: `%s`", fmtUsageBytes(dyn.MemUsed, dyn.MemTotal)))
		} else {
			lines = append(lines, fmt.Sprintf("• RAM: `%s` (Free: `%s`)", fmtUsageBytes(dyn.MemUsed, dyn.MemTotal), formatBytes(dyn.MemAvail)))
		}
	}
	if dyn.SwapTotal > 0 {
		lines = append(lines, fmt.Sprintf("• Swap: `%s`", fmtUsageBytes(dyn.SwapUsed, dyn.SwapTotal)))
	}
	if dyn.DiskTotal > 0 {
		if compact {
			lines = append(lines, fmt.Sprintf("• Storage: `%s`", fmtUsageBytes(dyn.DiskUsed, dyn.DiskTotal)))
		} else {
			lines = append(lines, fmt.Sprintf("• Storage: `%s` (Free: `%s`)", fmtUsageBytes(dyn.DiskUsed, dyn.DiskTotal), formatBytes(dyn.DiskAvail)))
		}
	}
	if dyn.Battery != "" {
		lines = append(lines, fmt.Sprintf("• Battery: `%s`", dyn.Battery))
	}
	if dyn.LoadAvg != "" && !compact {
		lines = append(lines, fmt.Sprintf("• Load Avg: `%s`", dyn.LoadAvg))
	}

	botUptime := fmtLongDuration(time.Since(botStartedAt))
	if dyn.SysUptime > 0 {
		lines = append(lines, fmt.Sprintf("• Uptime: Host `%s` | Bot `%s`", fmtLongDuration(dyn.SysUptime), botUptime))
	} else {
		lines = append(lines, fmt.Sprintf("• Bot Uptime: `%s`", botUptime))
	}

	lines = append(lines,
		fmt.Sprintf("• Runtime: `%s` | Go Heap `%s` / Sys `%s` | GR `%d`", runtime.Version(), formatBytes(ms.HeapAlloc), formatBytes(ms.Sys), runtime.NumGoroutine()),
		fmt.Sprintf("• Stream: Audio `%s` (`%dHz`) | Video `%d FPS` | Sesi: `%d`", audioPreset, meowcaller.SampleRate, videoFPS, b.sessionCount()),
	)
	return lines
}

func (b *Bot) buildSpecsText() string {
	now := time.Now()
	lines := []string{
		fmt.Sprintf("🖥️ *DETAIL SPESIFIKASI HOST* • `%s`", now.Format("15:04:05")),
		"━━━━━━━━━━━━━━━━━━━━",
	}
	lines = append(lines, b.formatSysSpecLines(false)...)
	lines = append(lines, "━━━━━━━━━━━━━━━━━━━━")
	return strings.Join(lines, "\n")
}

// --- Manajemen Sesi HAPGETA AI (File JSON, Env, CMD, WhatsApp) ---

func (b *Bot) initHapgetaSessions(ctx context.Context, reader *bufio.Reader) {
	if data, err := os.ReadFile(sessionsFile); err == nil {
		var saved []eltts.Session
		if json.Unmarshal(data, &saved) == nil {
			for _, s := range saved {
				b.tts.AddSession(s)
			}
		}
	}

	if b.sessionCount() > 0 {
		return
	}

	fmt.Println("\n[SETUP HAPGETA AI TTS]")
	fmt.Println("Pilih salah satu:")
	fmt.Println("  - Ketik 'auto' untuk daftar akun otomatis via mail.tm")
	fmt.Println("  - Ketik 'login <email> <password>' untuk login akun yang sudah ada")
	fmt.Println("  - Tempel '<token>:<userId>' (bisa banyak dipisah koma)")
	fmt.Println("  - Atau tekan Enter untuk lewati (bisa login nanti lewat WA)")
	fmt.Print("> ")
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	b.processCMDSessionLine(ctx, strings.TrimSpace(line))
}

func (b *Bot) listenCMDSessionInput(reader *bufio.Reader, logger zerolog.Logger) {
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		if err := b.processCMDSessionLine(context.Background(), raw); err != nil {
			logger.Warn().Err(err).Msg("Perintah sesi HAPGETA dari CMD gagal")
		}
	}
}

func (b *Bot) processCMDSessionLine(ctx context.Context, raw string) error {
	if raw == "" {
		return nil
	}
	low := strings.ToLower(raw)
	if low == "auto" || low == "hapauto" || low == ".hapauto" {
		b.logger.Info().Msg("Membuat akun HAPGETA AI otomatis via mail.tm...")
		reqCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		sess, err := b.tts.CreateAccount(reqCtx)
		if err != nil {
			fmt.Printf("[HAPGETA] Gagal daftar otomatis: %s\n", err.Error())
			return err
		}
		b.saveSessions()
		fmt.Printf("[HAPGETA] Akun otomatis aktif! Email: %s | UserID: %s | Total sesi: %d\n", sess.Email, sess.UserID, b.sessionCount())
		return nil
	}

	if strings.HasPrefix(low, "login ") || strings.HasPrefix(low, "haplogin ") || strings.HasPrefix(low, ".haplogin ") {
		parts := strings.Fields(raw)
		if len(parts) < 3 {
			fmt.Println("[HAPGETA] Format: login <email> <password>")
			return nil
		}
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		sess, err := b.tts.Login(reqCtx, parts[1], parts[2])
		if err != nil {
			fmt.Printf("[HAPGETA] Login gagal: %s\n", err.Error())
			return err
		}
		b.saveSessions()
		fmt.Printf("[HAPGETA] Login berhasil! Email: %s | UserID: %s | Total sesi: %d\n", sess.Email, sess.UserID, b.sessionCount())
		return nil
	}

	clean := raw
	for _, pfx := range []string{"addkey ", ".addkey ", "hapset ", ".hapset ", "key ", "apikey "} {
		if strings.HasPrefix(low, pfx) {
			clean = strings.TrimSpace(raw[len(pfx):])
			break
		}
	}
	if clean == "" {
		return nil
	}
	added := b.tts.AddAPIKeys(strings.Split(clean, ","))
	if added > 0 {
		b.saveSessions()
		b.logger.Info().Int("added", added).Int("total", b.sessionCount()).Msg("Sesi HAPGETA AI ditambahkan dari CMD")
	} else {
		b.logger.Info().Int("total", b.sessionCount()).Msg("Sesi sudah ada atau format tidak dikenali (pakai token:userId)")
	}
	return nil
}

func (b *Bot) saveSessions() {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	if b.tts == nil {
		return
	}
	sessions := b.tts.GetSessions()
	data, err := json.MarshalIndent(sessions, "", "  ")
	if err != nil {
		b.logger.Warn().Err(err).Msg("Gagal marshal sesi HAPGETA")
		return
	}
	if err := os.WriteFile(sessionsFile, data, 0o600); err != nil {
		b.logger.Warn().Err(err).Str("file", sessionsFile).Msg("Gagal menyimpan sesi HAPGETA")
	}
}

func (b *Bot) sessionCount() int {
	if b.tts == nil {
		return 0
	}
	return b.tts.SessionCount()
}

func maskToken(tok string) string {
	t := strings.TrimSpace(tok)
	if len(t) <= 10 {
		return "***"
	}
	return t[:6] + "..." + t[len(t)-4:]
}

func (b *Bot) handleEvent(evt interface{}) {
	switch v := evt.(type) {
	case *events.Connected:
		if b.wa.Store.ID != nil {
			b.logger.Info().Str("jid", b.wa.Store.ID.String()).Msg("Terhubung ke WhatsApp")
		}
	case *events.Message:
		go b.handleMessage(v)
	}
}

func (b *Bot) handleMessage(ev *events.Message) {
	if ev.Message == nil {
		return
	}
	text := extractText(ev.Message)
	if !strings.HasPrefix(text, prefix) {
		return
	}
	parts := strings.Fields(strings.TrimPrefix(text, prefix))
	if len(parts) == 0 {
		return
	}
	cmd := strings.ToLower(parts[0])
	args := parts[1:]

	ctx := context.Background()
	senderNum := b.resolvePN(ctx, ev.Info.Sender)
	if senderNum == "" && !ev.Info.IsGroup {
		senderNum = b.resolvePN(ctx, ev.Info.Chat)
	}

	if !ev.Info.IsFromMe && !b.isOwner(senderNum) {
		b.logger.Warn().Str("sender", ev.Info.Sender.String()).Str("cmd", cmd).Msg("Akses ditolak (bukan owner)")
		return
	}

	switch cmd {
	case "menu", "help":
		b.sendMenu(ctx, ev.Info.Chat)

	case "sysinfo", "specs", "spec", "device", "neofetch":
		b.reply(ev.Info.Chat, b.buildSpecsText())

	case "sethumb", "setthumb", "setthumbnail", "sethumbnail", "addthumb", "addsthumb", "addthumbnail", "addsthumbnail":
		b.handleSetThumbnail(ctx, ev)

	// --- HAPGETA AI Auth / Sesi ---
	case "haplogin":
		b.handleHapLogin(ctx, ev, args)

	case "hapcode":
		b.handleHapSendCode(ctx, ev, args)

	case "hapreg":
		b.handleHapRegister(ctx, ev, args)

	case "hapauto":
		b.handleHapAuto(ctx, ev)

	case "hapset", "addkey", "addapikey":
		b.handleHapSetSession(ev, args)

	case "hapsetall", "setkeys", "setapikeys":
		b.handleHapReplaceSessions(ev, args)

	case "haplist", "apikeys", "keycount":
		b.handleHapListSessions(ev)

	case "hapdel":
		b.handleHapDeleteSession(ev, args)

	// --- TTS & Call ---
	case "tts":
		b.handleTTSCommand(ctx, ev, args)

	case "buattss", "maketts":
		b.handleMakeTTSCommand(ctx, ev, args)

	case "calltts":
		b.handleCallTTSDraftCommand(ctx, ev, senderNum, args)

	case "ttscall":
		b.handleTTSCallCommand(ctx, ev, senderNum, args)

	case "addowner":
		if len(args) == 0 {
			b.reply(ev.Info.Chat, fmt.Sprintf("Format: %saddowner 6281234567890", prefix))
			return
		}
		num := normalizePhone(args[0])
		if len(num) < 8 {
			b.reply(ev.Info.Chat, "Nomor tidak valid.")
			return
		}
		b.addOwner(num)
		b.reply(ev.Info.Chat, fmt.Sprintf("Owner ditambahkan: %s", num))

	case "status":
		b.callMu.Lock()
		act := b.active
		b.callMu.Unlock()
		if act == nil {
			b.reply(ev.Info.Chat, fmt.Sprintf("Tidak ada panggilan aktif.\nSesi HAPGETA aktif: %d", b.sessionCount()))
			return
		}
		dur := fmtDuration(time.Since(act.startedAt).Seconds())
		if dur == "" {
			dur = "0:00"
		}
		extra := ""
		if act.mode == modeVideo {
			extra = fmt.Sprintf("\nVideo FPS: %d", videoFPS)
		}
		b.reply(ev.Info.Chat, fmt.Sprintf("%s aktif ke +%s\nDurasi: %s\nAudio Preset: %s%s\nMedia: %s", act.mode.label(), act.target, dur, audioPreset, extra, act.label))

	case "hangup", "stop":
		if b.stopActive(true) {
			b.reply(ev.Info.Chat, "Panggilan dihentikan.")
		} else {
			b.reply(ev.Info.Chat, "Tidak ada panggilan aktif.")
		}

	case "listmedia", "media":
		b.handleListMedia(ev.Info.Chat)

	case "cari", "vidsearch", "ytsearch":
		b.handleVidSearch(ctx, ev, senderNum, args)

	case "pilih", "playno":
		b.handlePick(ctx, ev, senderNum, args, modeVideo)

	case "piliha", "pilihaudio", "playaudio":
		b.handlePick(ctx, ev, senderNum, args, modeAudio)

	case "vidplay", "ytvc":
		b.handleCallCommand(ctx, ev, senderNum, args, modeVideo)

	case "audplay", "ytaud", "ytaudio", "callaudio":
		b.handleCallCommand(ctx, ev, senderNum, args, modeAudio)

	case "multicall", "multiaud":
		b.handleMultiCall(ev, args, modeAudio)

	case "multivc", "multivid":
		b.handleMultiCall(ev, args, modeVideo)

	case "stopmulti", "cancelmulti":
		if b.stopMultiCall() {
			b.reply(ev.Info.Chat, "Antrian multi-call dihentikan.")
		} else {
			b.reply(ev.Info.Chat, "Tidak ada antrian multi-call yang aktif.")
		}
	}
}

func greetingLine(now time.Time) string {
	h := now.Hour()
	switch {
	case h >= 4 && h < 11:
		return "🌅 *Selamat pagi!* Lagi santai atau lagi ngebut ngerjain apa nih?"
	case h >= 11 && h < 15:
		return "☀️ *Selamat siang!* Udah makan siang belum? Mau call atau tes TTS apa hari ini?"
	case h >= 15 && h < 18:
		return "🌇 *Selamat sore!* Gimana harinya sejauh ini, ada yang mau diputerin?"
	default:
		return "🌙 *Selamat malam!* Masih lembur atau lagi nemenin siapa nih?"
	}
}

func formatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func (b *Bot) buildMenuText() string {
	now := time.Now()
	lines := []string{
		greetingLine(now),
		fmt.Sprintf("⚡ *WA CALL BOT* `%s` • `%s`", botVersion, now.Format("15:04:05")),
		"━━━━━━━━━━━━━━━━━━━━",
		"🖥️ *SYSTEM & DEVICE SPECS*",
	}
	lines = append(lines, b.formatSysSpecLines(true)...)
	lines = append(lines,
		"",
		fmt.Sprintf("🔐 *AKUN HAPGETA AI* _(%d sesi aktif)_", b.sessionCount()),
		fmt.Sprintf("• `%shapauto` — Daftar akun otomatis (mail.tm)", prefix),
		fmt.Sprintf("• `%shapcode <email>` — Kirim kode verifikasi email", prefix),
		fmt.Sprintf("• `%shapreg <email> <pass> <kode>` — Daftar manual", prefix),
		fmt.Sprintf("• `%shaplogin <email> <pass>` — Login akun", prefix),
		fmt.Sprintf("• `%shapset <token> <userId>` — Tambah sesi manual", prefix),
		fmt.Sprintf("• `%shaplist` / `%shapdel <no>` — Kelola sesi", prefix),
		"",
		fmt.Sprintf("🔊 *TEXT TO SPEECH* _(%s)_", b.ttsLimitLabel()),
		fmt.Sprintf("• `%stts <teks>` — Kirim audio TTS ke chat", prefix),
		fmt.Sprintf("• `%sbuattss <teks>` — Buat draft TTS dulu (aman)", prefix),
		fmt.Sprintf("• `%scalltts <id> [628xxx]` — Panggil pakai draft TTS", prefix),
		fmt.Sprintf("• `%sttscall [628xxx] <teks>` — Buat TTS & langsung call", prefix),
		"",
		"🎥 *VIDEO CALL (VIDEO + AUDIO)*",
		fmt.Sprintf("• `%svidplay [628xxx] <judul/link YT | file>`", prefix),
		fmt.Sprintf("• `%sytvc <judul/link YT>`", prefix),
		fmt.Sprintf("• Reply video/dokumen → `%svidplay [628xxx]`", prefix),
		"",
		"📞 *VOICE CALL (AUDIO-ONLY)*",
		fmt.Sprintf("• `%saudplay [628xxx] <judul/link YT | file>`", prefix),
		fmt.Sprintf("• `%sytaud` / `%sytaudio` / `%scallaudio`", prefix, prefix, prefix),
		fmt.Sprintf("• Reply audio/VN/video → `%saudplay [628xxx]`", prefix),
		"",
		"🔎 *PENCARIAN & MEDIA LOKAL*",
		fmt.Sprintf("• `%scari <judul>` — Lihat 5 hasil YT", prefix),
		fmt.Sprintf("• `%spilih <1-5> [628xxx]` — Putar hasil (VC)", prefix),
		fmt.Sprintf("• `%spiliha <1-5> [628xxx]` — Putar hasil (Voice Call)", prefix),
		fmt.Sprintf("• `%slistmedia` — Daftar file di `%s/`", prefix, mediaDir),
		"",
		"⚙️ *KONTROL & ANTRIAN*",
		fmt.Sprintf("• `%shangup` / `%sstop` — Akhiri panggilan aktif", prefix, prefix),
		fmt.Sprintf("• `%sstatus` — Info panggilan berjalan", prefix),
		fmt.Sprintf("• `%ssysinfo` / `%sspecs` — Detail lengkap spek HP/VPS", prefix, prefix),
		fmt.Sprintf("• `%ssethumbnail` / `%saddsthumbnail` — Set thumbnail menu (reply/caption foto)", prefix, prefix),
		fmt.Sprintf("• `%smulticall <no1> <no2> ...` — Antrian Voice Call", prefix),
		fmt.Sprintf("• `%smultivc <no1> <no2> ...` — Antrian Video Call", prefix),
		fmt.Sprintf("• `%sstopmulti` — Hentikan antrian multi-call", prefix),
		fmt.Sprintf("• `%saddowner <628xxx>` — Tambah owner", prefix),
		"━━━━━━━━━━━━━━━━━━━━",
	)
	return strings.Join(lines, "\n")
}

func (b *Bot) sendMenu(ctx context.Context, chat types.JID) {
	caption := b.buildMenuText()
	thumbPath := menuThumbPath()
	thumbData, err := os.ReadFile(thumbPath)
	if err == nil && len(thumbData) > 0 {
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		up, upErr := b.wa.Upload(reqCtx, thumbData, whatsmeow.MediaImage)
		if upErr == nil {
			mime := http.DetectContentType(thumbData)
			if !strings.HasPrefix(mime, "image/") {
				mime = "image/jpeg"
			}
			_, sendErr := b.wa.SendMessage(reqCtx, chat, &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{
					URL:           proto.String(up.URL),
					DirectPath:    proto.String(up.DirectPath),
					MediaKey:      up.MediaKey,
					FileEncSHA256: up.FileEncSHA256,
					FileSHA256:    up.FileSHA256,
					FileLength:    proto.Uint64(up.FileLength),
					Mimetype:      proto.String(mime),
					Caption:       proto.String(caption),
				},
			})
			if sendErr == nil {
				return
			}
			b.logger.Warn().Err(sendErr).Msg("Gagal kirim menu dengan thumb.jpg, fallback teks")
		} else {
			b.logger.Warn().Err(upErr).Str("path", thumbPath).Msg("Gagal upload thumb.jpg, fallback teks")
		}
	}
	b.reply(chat, caption)
}

// --- Thumbnail Menu (Reply Media / Caption) ---

type replyImage struct {
	image   *waE2E.ImageMessage
	doc     *waE2E.DocumentMessage
	fileLen uint64
	mime    string
	ext     string
	label   string
}

func extractReplyImage(msg *waE2E.Message) (*replyImage, error) {
	if im := msg.GetImageMessage(); im != nil {
		return &replyImage{
			image:   im,
			fileLen: im.GetFileLength(),
			mime:    im.GetMimetype(),
			ext:     imageExtFromMime(im.GetMimetype(), ""),
			label:   "Foto Caption",
		}, nil
	}
	if dm := msg.GetDocumentMessage(); dm != nil {
		if ri, ok := classifyDocImage(dm); ok {
			return ri, nil
		}
		return nil, fmt.Errorf("dokumen bukan gambar yang didukung (%s)", firstNonEmpty(dm.GetFileName(), dm.GetMimetype(), "tidak dikenal"))
	}
	quoted := msg.GetExtendedTextMessage().GetContextInfo().GetQuotedMessage()
	if quoted == nil {
		return nil, nil
	}
	if im := quoted.GetImageMessage(); im != nil {
		return &replyImage{
			image:   im,
			fileLen: im.GetFileLength(),
			mime:    im.GetMimetype(),
			ext:     imageExtFromMime(im.GetMimetype(), ""),
			label:   "Foto Reply",
		}, nil
	}
	if dm := quoted.GetDocumentMessage(); dm != nil {
		if ri, ok := classifyDocImage(dm); ok {
			return ri, nil
		}
		return nil, fmt.Errorf("dokumen reply bukan gambar yang didukung (%s)", firstNonEmpty(dm.GetFileName(), dm.GetMimetype(), "tidak dikenal"))
	}
	return nil, nil
}

func classifyDocImage(dm *waE2E.DocumentMessage) (*replyImage, bool) {
	name := strings.TrimSpace(dm.GetFileName())
	mime := strings.TrimSpace(strings.Split(strings.ToLower(dm.GetMimetype()), ";")[0])
	ext := strings.ToLower(filepath.Ext(name))
	if !imageExts[ext] && !strings.HasPrefix(mime, "image/") {
		return nil, false
	}
	return &replyImage{
		doc:     dm,
		fileLen: dm.GetFileLength(),
		mime:    dm.GetMimetype(),
		ext:     imageExtFromMime(mime, ext),
		label:   firstNonEmpty(name, "Dokumen Gambar"),
	}, true
}

func imageExtFromMime(mime, fallbackExt string) string {
	m := strings.TrimSpace(strings.Split(strings.ToLower(mime), ";")[0])
	switch m {
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	}
	if imageExts[fallbackExt] {
		return fallbackExt
	}
	return ".jpg"
}

func (b *Bot) handleSetThumbnail(ctx context.Context, ev *events.Message) {
	ri, err := extractReplyImage(ev.Message)
	if err != nil {
		b.reply(ev.Info.Chat, err.Error())
		return
	}
	if ri == nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Reply foto/gambar atau kirim foto dengan caption *%ssethumbnail* / *%saddsthumbnail*.", prefix, prefix))
		return
	}
	if ri.fileLen > maxThumbBytes {
		b.reply(ev.Info.Chat, fmt.Sprintf("Ukuran gambar terlalu besar (maks %d MB).", maxThumbBytes/(1024*1024)))
		return
	}

	dlCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	var raw []byte
	if ri.image != nil {
		raw, err = b.wa.Download(dlCtx, ri.image)
	} else if ri.doc != nil {
		raw, err = b.wa.Download(dlCtx, ri.doc)
	}
	if err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal mengunduh gambar: %s", err.Error()))
		return
	}
	if len(raw) == 0 {
		b.reply(ev.Info.Chat, "Gambar kosong.")
		return
	}
	if len(raw) > maxThumbBytes {
		b.reply(ev.Info.Chat, fmt.Sprintf("Ukuran gambar melebihi batas %d MB.", maxThumbBytes/(1024*1024)))
		return
	}

	thumbPath := menuThumbPath()
	if err := os.MkdirAll(filepath.Dir(thumbPath), 0o755); err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal menyiapkan folder thumbnail: %s", err.Error()))
		return
	}

	rawTmp := filepath.Join(tmpDir, fmt.Sprintf("thumb-src-%d%s", time.Now().UnixNano(), ri.ext))
	if err := os.WriteFile(rawTmp, raw, 0o644); err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal menyimpan file sementara: %s", err.Error()))
		return
	}
	defer os.Remove(rawTmp)

	tmpOut := filepath.Join(tmpDir, fmt.Sprintf("thumb-out-%d.jpg", time.Now().UnixNano()))
	defer os.Remove(tmpOut)

	// Normalisasi ke JPEG agar konsisten untuk thumbnail menu.
	ffCmd := exec.CommandContext(dlCtx, "ffmpeg",
		"-y", "-hide_banner", "-loglevel", "error",
		"-i", rawTmp,
		"-frames:v", "1",
		"-vf", "scale='min(1280,iw)':'min(1280,ih)':force_original_aspect_ratio=decrease",
		"-q:v", "3",
		tmpOut,
	)
	var jpgBytes []byte
	if ffErr := ffCmd.Run(); ffErr == nil {
		jpgBytes, err = os.ReadFile(tmpOut)
	} else {
		b.logger.Warn().Err(ffErr).Msg("ffmpeg convert thumb gagal, cek raw image")
		if strings.HasPrefix(http.DetectContentType(raw), "image/") {
			jpgBytes = raw
			err = nil
		} else {
			err = ffErr
		}
	}
	if err != nil || len(jpgBytes) == 0 {
		b.reply(ev.Info.Chat, "Gagal memproses gambar thumbnail.")
		return
	}

	if err := os.WriteFile(thumbPath, jpgBytes, 0o644); err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal menyimpan %s: %s", thumbPath, err.Error()))
		return
	}

	b.reply(ev.Info.Chat, fmt.Sprintf(
		"✅ Thumbnail berhasil diperbarui (`%s`, %.1f KB) dari *%s*.\nCek hasilnya dengan *%smenu*.",
		thumbPath, float64(len(jpgBytes))/1024, ri.label, prefix,
	))
}

// --- Handler Auth HAPGETA AI ---

func (b *Bot) handleHapLogin(ctx context.Context, ev *events.Message, args []string) {
	if len(args) < 2 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: *%shaplogin <email> <password>*", prefix))
		return
	}
	email := strings.TrimSpace(args[0])
	password := args[1]

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	sess, err := b.tts.Login(reqCtx, email, password)
	if err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Login HAPGETA gagal: %s", err.Error()))
		return
	}
	b.saveSessions()

	b.reply(ev.Info.Chat, strings.Join([]string{
		"✅ *Login HAPGETA AI berhasil*",
		fmt.Sprintf("• Email: %s", sess.Email),
		fmt.Sprintf("• User ID: `%s`", sess.UserID),
		fmt.Sprintf("• Total sesi aktif: %d", b.sessionCount()),
		"",
		fmt.Sprintf("Siap dipakai: *%stts Halo tes* atau *%sbuattss Halo tes*", prefix, prefix),
	}, "\n"))
}

func (b *Bot) handleHapSendCode(ctx context.Context, ev *events.Message, args []string) {
	if len(args) < 1 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: *%shapcode <email>*", prefix))
		return
	}
	email := strings.TrimSpace(args[0])

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := b.tts.SendEmailCode(reqCtx, email, 0); err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal kirim kode ke %s: %s", email, err.Error()))
		return
	}
	b.reply(ev.Info.Chat, fmt.Sprintf("✅ Kode verifikasi dikirim ke *%s*.\nCek inbox lalu daftar dengan:\n*%shapreg %s <password_8-14_char> <KODE>*", email, prefix, email))
}

func (b *Bot) handleHapRegister(ctx context.Context, ev *events.Message, args []string) {
	if len(args) < 3 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: *%shapreg <email> <password> <kode>*\n_(password 8-14 karakter, huruf + angka)_", prefix))
		return
	}
	email := strings.TrimSpace(args[0])
	password := args[1]
	code := strings.TrimSpace(args[2])

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	sess, err := b.tts.Register(reqCtx, email, password, code)
	if err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Registrasi HAPGETA gagal: %s", err.Error()))
		return
	}
	b.saveSessions()

	b.reply(ev.Info.Chat, strings.Join([]string{
		"✅ *Registrasi & Login HAPGETA AI berhasil*",
		fmt.Sprintf("• Email: %s", sess.Email),
		fmt.Sprintf("• User ID: `%s`", sess.UserID),
		fmt.Sprintf("• Total sesi aktif: %d", b.sessionCount()),
	}, "\n"))
}

func (b *Bot) handleHapAuto(ctx context.Context, ev *events.Message) {
	b.reply(ev.Info.Chat, "Membuat akun HAPGETA AI otomatis via mail.tm (maks ~120 detik)...")

	reqCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	sess, err := b.tts.CreateAccount(reqCtx)
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal CreateAccount HAPGETA via mail.tm")
		b.reply(ev.Info.Chat, fmt.Sprintf("Daftar otomatis gagal: %s\n\nAlternatif manual:\n1. *%shapcode emailkamu@domain.com*\n2. *%shapreg emailkamu@domain.com Pass1234 KODE*", err.Error(), prefix, prefix))
		return
	}
	b.saveSessions()

	b.reply(ev.Info.Chat, strings.Join([]string{
		"✅ *Akun HAPGETA AI otomatis berhasil dibuat*",
		fmt.Sprintf("• Email: %s", sess.Email),
		fmt.Sprintf("• User ID: `%s`", sess.UserID),
		fmt.Sprintf("• Total sesi aktif: %d", b.sessionCount()),
		"",
		fmt.Sprintf("Langsung tes: *%stts Halo dunia*", prefix),
	}, "\n"))
}

func (b *Bot) handleHapSetSession(ev *events.Message, args []string) {
	if len(args) == 0 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format:\n• %shapset <token> <userId>\n• %shapset <token:userId,token2:userId2>", prefix, prefix))
		return
	}
	added := 0
	if len(args) == 2 && !strings.Contains(args[0], ":") && !strings.Contains(args[0], "|") && !strings.Contains(args[0], ",") {
		spec := strings.TrimSpace(args[0]) + ":" + strings.TrimSpace(args[1])
		if b.tts.AddSessionFromSpec(spec) {
			added = 1
		}
	} else {
		added = b.tts.AddAPIKeys(strings.Split(strings.Join(args, ","), ","))
	}
	b.saveSessions()
	b.reply(ev.Info.Chat, fmt.Sprintf("Sesi HAPGETA ditambahkan: +%d (total aktif: %d)", added, b.sessionCount()))
}

func (b *Bot) handleHapReplaceSessions(ev *events.Message, args []string) {
	if len(args) == 0 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: %shapsetall <token1:userId1,token2:userId2>", prefix))
		return
	}
	total := b.tts.SetAPIKeys(strings.Split(strings.Join(args, ","), ","))
	b.saveSessions()
	b.reply(ev.Info.Chat, fmt.Sprintf("Daftar sesi HAPGETA diperbarui. Total aktif: %d", total))
}

func (b *Bot) handleHapListSessions(ev *events.Message) {
	sessions := b.tts.GetSessions()
	if len(sessions) == 0 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Belum ada sesi HAPGETA AI aktif.\nPakai *%shapauto* atau *%shaplogin <email> <pass>* atau *%shapset <token> <userId>*.", prefix, prefix, prefix))
		return
	}
	lines := []string{fmt.Sprintf("*Sesi HAPGETA AI aktif (%d):*", len(sessions)), ""}
	for i, s := range sessions {
		label := firstNonEmpty(s.Email, s.Nickname, "manual")
		lines = append(lines, fmt.Sprintf("%d. %s | UID: `%s` | Tok: `%s`", i+1, label, firstNonEmpty(s.UserID, "-"), maskToken(s.Token)))
	}
	lines = append(lines, "", fmt.Sprintf("Hapus sesi: *%shapdel <nomor>*", prefix))
	b.reply(ev.Info.Chat, strings.Join(lines, "\n"))
}

func (b *Bot) handleHapDeleteSession(ev *events.Message, args []string) {
	if len(args) == 0 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: *%shapdel <nomor>* (cek di *%shaplist*)", prefix, prefix))
		return
	}
	idx, err := strconv.Atoi(args[0])
	if err != nil || idx < 1 {
		b.reply(ev.Info.Chat, "Nomor sesi tidak valid.")
		return
	}
	removed, ok := b.tts.RemoveSession(idx - 1)
	if !ok {
		b.reply(ev.Info.Chat, fmt.Sprintf("Sesi nomor %d tidak ditemukan.", idx))
		return
	}
	b.saveSessions()
	b.reply(ev.Info.Chat, fmt.Sprintf("Sesi dihapus: %s (sisa aktif: %d)", firstNonEmpty(removed.Email, removed.UserID, maskToken(removed.Token)), b.sessionCount()))
}

// --- Validasi, Draft, & Handler TTS ---

func (b *Bot) ttsLimitLabel() string {
	if ttsMaxChars <= 0 {
		return "tanpa batas lokal"
	}
	return fmt.Sprintf("maks %d karakter", ttsMaxChars)
}

func (b *Bot) validateTTSText(text string) (string, error) {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return "", errors.New("teks TTS tidak boleh kosong")
	}
	if ttsMaxChars > 0 {
		charLen := utf8.RuneCountInString(clean)
		if charLen > ttsMaxChars {
			return "", fmt.Errorf("teks terlalu panjang (%d karakter, batas %d karakter/teks)", charLen, ttsMaxChars)
		}
	}
	return clean, nil
}

func audioExtFromContentType(ct string) string {
	mime := strings.TrimSpace(strings.Split(strings.ToLower(ct), ";")[0])
	switch mime {
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/mp4", "audio/x-m4a", "audio/m4a":
		return ".m4a"
	case "audio/aac":
		return ".aac"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	default:
		return ".mp3"
	}
}

func audioMimeFromContentType(ct string) string {
	mime := strings.TrimSpace(strings.Split(strings.ToLower(ct), ";")[0])
	if strings.HasPrefix(mime, "audio/") {
		return mime
	}
	return "audio/mpeg"
}

func (b *Bot) storeTTSDraft(draft ttsDraft) {
	b.ttsMu.Lock()
	defer b.ttsMu.Unlock()

	now := time.Now()
	for k, d := range b.ttsDrafts {
		if now.Sub(d.createdAt) > ttsDraftTTL {
			_ = os.Remove(d.path)
			delete(b.ttsDrafts, k)
		}
	}
	if len(b.ttsDrafts) >= maxTTSDrafts {
		var oldestID string
		var oldestTime time.Time
		for k, d := range b.ttsDrafts {
			if oldestID == "" || d.createdAt.Before(oldestTime) {
				oldestID = k
				oldestTime = d.createdAt
			}
		}
		if oldestID != "" {
			if old, ok := b.ttsDrafts[oldestID]; ok {
				_ = os.Remove(old.path)
			}
			delete(b.ttsDrafts, oldestID)
		}
	}
	b.ttsDrafts[draft.id] = draft
}

func (b *Bot) peekTTSDraft(id string) (ttsDraft, bool) {
	b.ttsMu.Lock()
	defer b.ttsMu.Unlock()
	d, ok := b.ttsDrafts[id]
	if !ok {
		return ttsDraft{}, false
	}
	if time.Since(d.createdAt) > ttsDraftTTL {
		_ = os.Remove(d.path)
		delete(b.ttsDrafts, id)
		return ttsDraft{}, false
	}
	return d, true
}

func (b *Bot) deleteTTSDraft(id string) {
	b.ttsMu.Lock()
	defer b.ttsMu.Unlock()
	delete(b.ttsDrafts, id)
}

func (b *Bot) handleTTSCommand(ctx context.Context, ev *events.Message, args []string) {
	if b.tts == nil {
		b.reply(ev.Info.Chat, "Modul TTS belum diinisialisasi.")
		return
	}
	rawText := strings.TrimSpace(strings.Join(args, " "))
	cleanText, err := b.validateTTSText(rawText)
	if err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("%s.\nContoh: %stts Halo, ini pesan suara.", err.Error(), prefix))
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	res, err := b.tts.Synthesize(reqCtx, cleanText, eltts.Options{})
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal menghasilkan TTS HAPGETA")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal membuat audio TTS: %s", err.Error()))
		return
	}

	up, err := b.wa.Upload(reqCtx, res.Audio, whatsmeow.MediaAudio)
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal upload audio TTS ke WhatsApp")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal mengunggah audio ke WhatsApp: %s", err.Error()))
		return
	}

	mime := audioMimeFromContentType(res.ContentType)
	_, sendErr := b.wa.SendMessage(reqCtx, ev.Info.Chat, &waE2E.Message{
		AudioMessage: &waE2E.AudioMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(up.FileLength),
			Mimetype:      proto.String(mime),
			PTT:           proto.Bool(false),
		},
	})
	if sendErr != nil {
		b.logger.Error().Err(sendErr).Msg("Gagal mengirim audio TTS ke chat")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal mengirim audio TTS: %s", sendErr.Error()))
	}
}

func (b *Bot) handleMakeTTSCommand(ctx context.Context, ev *events.Message, args []string) {
	if b.tts == nil {
		b.reply(ev.Info.Chat, "Modul TTS belum diinisialisasi.")
		return
	}
	rawText := strings.TrimSpace(strings.Join(args, " "))
	cleanText, err := b.validateTTSText(rawText)
	if err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("%s.\nContoh: %sbuattss Halo, ini pesan suara.", err.Error(), prefix))
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	res, err := b.tts.Synthesize(reqCtx, cleanText, eltts.Options{})
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal membuat draft TTS HAPGETA")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal membuat audio TTS: %s", err.Error()))
		return
	}

	draftID := fmt.Sprintf("tts_%d", time.Now().UnixNano())
	ext := audioExtFromContentType(res.ContentType)
	tmpPath := filepath.Join(tmpDir, fmt.Sprintf("reply-%s%s", draftID, ext))
	if err := os.WriteFile(tmpPath, res.Audio, 0o644); err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal menyimpan draft TTS: %s", err.Error()))
		return
	}

	charCount := utf8.RuneCountInString(cleanText)
	b.storeTTSDraft(ttsDraft{
		id:        draftID,
		path:      tmpPath,
		text:      cleanText,
		chars:     charCount,
		cost:      res.CharacterCost,
		createdAt: time.Now(),
	})

	b.reply(ev.Info.Chat, strings.Join([]string{
		"✅ *Draft TTS siap (belum memanggil)*",
		fmt.Sprintf("• ID: `%s`", draftID),
		fmt.Sprintf("• Panjang: %d karakter | Size: %.1f KB", charCount, float64(len(res.Audio))/1024),
		fmt.Sprintf("• Teks: %q", cleanText),
		"",
		fmt.Sprintf("Panggil sekarang: *%scalltts %s [62812xxx]*", prefix, draftID),
	}, "\n"))
}

func (b *Bot) handleCallTTSDraftCommand(ctx context.Context, ev *events.Message, senderNum string, args []string) {
	if len(args) == 0 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: %scalltts <id_tts> [62812xxx]", prefix))
		return
	}

	draftID := strings.TrimSpace(args[0])
	var targetNum string
	if len(args) >= 2 && isPhoneArg(args[1], true, false) {
		targetNum = normalizePhone(args[1])
	} else {
		targetNum = b.defaultTarget(ctx, ev, senderNum)
	}

	if targetNum == "" {
		b.reply(ev.Info.Chat, fmt.Sprintf("Nomor target tidak terdeteksi. Pakai: %scalltts %s 62812xxx", prefix, draftID))
		return
	}

	draft, ok := b.peekTTSDraft(draftID)
	if !ok {
		b.reply(ev.Info.Chat, fmt.Sprintf("Draft TTS *%s* tidak ditemukan atau sudah kedaluwarsa. Buat ulang dengan *%sbuattss <teks>*.", draftID, prefix))
		return
	}
	if _, err := os.Stat(draft.path); err != nil {
		b.deleteTTSDraft(draftID)
		b.reply(ev.Info.Chat, fmt.Sprintf("File draft TTS *%s* tidak tersedia di disk. Buat ulang dengan *%sbuattss <teks>*.", draftID, prefix))
		return
	}

	// Kirim keepTempOnPreFail=true agar draft tidak hangus jika nomor bukan WA / dial gagal.
	started := b.startCall(ev, targetNum, modeAudio, mediaSource{
		urls:     []string{draft.path},
		tempFile: draft.path,
		label:    fmt.Sprintf("TTS [%s]: %q", draft.id, draft.text),
		isLocal:  true,
	}, true)
	if started {
		b.deleteTTSDraft(draftID)
	}
}

func (b *Bot) handleTTSCallCommand(ctx context.Context, ev *events.Message, senderNum string, args []string) {
	if b.tts == nil {
		b.reply(ev.Info.Chat, "Modul TTS belum diinisialisasi.")
		return
	}
	if len(args) == 0 {
		b.reply(ev.Info.Chat, fmt.Sprintf("Format: %sttscall [62812xxx] <teks> (%s)", prefix, b.ttsLimitLabel()))
		return
	}

	var targetNum, rawText string
	if isPhoneArg(args[0], false, len(args) >= 2) {
		targetNum = normalizePhone(args[0])
		rawText = strings.TrimSpace(strings.Join(args[1:], " "))
	} else {
		targetNum = b.defaultTarget(ctx, ev, senderNum)
		rawText = strings.TrimSpace(strings.Join(args, " "))
	}

	cleanText, err := b.validateTTSText(rawText)
	if err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("%s.\nFormat: %sttscall [62812xxx] <teks>", err.Error(), prefix))
		return
	}
	if targetNum == "" {
		b.reply(ev.Info.Chat, fmt.Sprintf("Nomor target tidak terdeteksi. Pakai: %sttscall 62812xxx <teks>", prefix))
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	res, err := b.tts.Synthesize(reqCtx, cleanText, eltts.Options{})
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal membuat audio TTS untuk call")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal membuat audio TTS: %s", err.Error()))
		return
	}

	ext := audioExtFromContentType(res.ContentType)
	tmpPath := filepath.Join(tmpDir, fmt.Sprintf("reply-tts-%d%s", time.Now().UnixNano(), ext))
	if err := os.WriteFile(tmpPath, res.Audio, 0o644); err != nil {
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal menyimpan file TTS sementara: %s", err.Error()))
		return
	}

	b.startCall(ev, targetNum, modeAudio, mediaSource{
		urls:     []string{tmpPath},
		tempFile: tmpPath,
		label:    fmt.Sprintf("TTS: %q", cleanText),
		isLocal:  true,
	}, false)
}

func (b *Bot) handleListMedia(chat types.JID) {
	var files []string
	err := filepath.WalkDir(mediaDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !videoExts[ext] && !audioExts[ext] {
			return nil
		}
		rel, err := filepath.Rel(mediaDir, path)
		if err != nil {
			return nil
		}
		tag := "Audio"
		if videoExts[ext] {
			tag = "Video"
		}
		sizeMB := 0.0
		if fi, err := d.Info(); err == nil {
			sizeMB = float64(fi.Size()) / (1024 * 1024)
		}
		files = append(files, fmt.Sprintf("[%s] %s (%.1f MB)", tag, filepath.ToSlash(rel), sizeMB))
		return nil
	})
	if err != nil {
		b.reply(chat, fmt.Sprintf("Gagal membaca folder %s: %s", mediaDir, err.Error()))
		return
	}
	if len(files) == 0 {
		b.reply(chat, fmt.Sprintf("Folder *%s/* masih kosong.\nTaruh file audio/video (mp3, m4a, ogg, mp4, dll.) di sana lalu putar dengan:\n• %saudplay namafile.mp3\n• %svidplay namafile.mp4", mediaDir, prefix, prefix))
		return
	}
	sort.Strings(files)
	extra := 0
	if len(files) > maxListMediaItems {
		extra = len(files) - maxListMediaItems
		files = files[:maxListMediaItems]
	}
	lines := []string{fmt.Sprintf("*Media lokal di %s/:*", mediaDir), ""}
	for i, f := range files {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, f))
	}
	if extra > 0 {
		lines = append(lines, fmt.Sprintf("...dan %d file lainnya.", extra))
	}
	lines = append(lines, "", fmt.Sprintf("Putar: *%saudplay <path>* atau *%svidplay <path>*", prefix, prefix))
	b.reply(chat, strings.Join(lines, "\n"))
}

func (b *Bot) handleCallCommand(ctx context.Context, ev *events.Message, senderNum string, args []string, mode callMode) {
	rm, rmErr := extractReplyMedia(ev.Message)
	hasNum := len(args) > 0 && isPhoneArg(args[0], rm != nil && len(args) == 1, len(args) >= 2)

	var targetNum string
	var query string
	if hasNum {
		targetNum = normalizePhone(args[0])
		query = strings.TrimSpace(strings.Join(args[1:], " "))
	} else {
		targetNum = b.defaultTarget(ctx, ev, senderNum)
		query = strings.TrimSpace(strings.Join(args, " "))
	}

	if targetNum == "" {
		b.reply(ev.Info.Chat, fmt.Sprintf("Nomor target tidak terdeteksi. Pakai: %s%s 62812xxx <judul/link/path>", prefix, modeCmdName(mode)))
		return
	}

	var src mediaSource
	if query != "" {
		if isURL(query) {
			b.reply(ev.Info.Chat, fmt.Sprintf("Mengambil stream YouTube (%s): *%s*...", mode.label(), query))
			res, err := resolveYouTube(ctx, query, mode == modeAudio)
			if err != nil {
				b.logger.Error().Err(err).Str("query", query).Str("mode", string(mode)).Msg("YouTubeUltra gagal")
				b.reply(ev.Info.Chat, fmt.Sprintf("Gagal ambil stream YouTube:\n%s", err.Error()))
				return
			}
			src = buildYTMediaSource(res, b.logger, mode)
		} else if localPath, isVideoFile, matched, err := resolveLocalMediaPath(query); err != nil {
			b.reply(ev.Info.Chat, err.Error())
			return
		} else if matched {
			if mode == modeVideo && !isVideoFile {
				mode = modeAudio
				b.reply(ev.Info.Chat, "File lokal hanya berisi audio, beralih ke mode Voice Call.")
			}
			src = mediaSource{
				urls:    []string{localPath},
				label:   filepath.Base(localPath),
				isLocal: true,
			}
		} else {
			b.reply(ev.Info.Chat, fmt.Sprintf("Mencari stream YouTube (%s): *%s*...", mode.label(), query))
			res, err := resolveYouTube(ctx, query, mode == modeAudio)
			if err != nil {
				b.logger.Error().Err(err).Str("query", query).Str("mode", string(mode)).Msg("YouTubeUltra gagal")
				b.reply(ev.Info.Chat, fmt.Sprintf("Gagal ambil stream YouTube:\n%s", err.Error()))
				return
			}
			src = buildYTMediaSource(res, b.logger, mode)
		}
	} else if rmErr != nil {
		b.reply(ev.Info.Chat, rmErr.Error())
		return
	} else if rm != nil {
		if mode == modeVideo && !rm.isVideo {
			mode = modeAudio
			b.reply(ev.Info.Chat, "Media reply berupa audio, beralih ke mode Voice Call.")
		}
		b.reply(ev.Info.Chat, fmt.Sprintf("Mengunduh media reply (%s)...", rm.label))
		path, err := b.downloadTempMedia(ctx, rm)
		if err != nil {
			b.logger.Error().Err(err).Str("label", rm.label).Msg("Gagal download media reply")
			b.reply(ev.Info.Chat, fmt.Sprintf("Gagal membaca media reply: %s", err.Error()))
			return
		}
		src = mediaSource{
			urls:     []string{path},
			tempFile: path,
			label:    rm.label,
			isLocal:  true,
		}
	} else {
		b.reply(ev.Info.Chat, strings.Join([]string{
			"Format perintah:",
			fmt.Sprintf("• %s%s <judul/link YT>", prefix, modeCmdName(mode)),
			fmt.Sprintf("• %s%s 62812xxx <judul/link YT>", prefix, modeCmdName(mode)),
			fmt.Sprintf("• %s%s <file di folder %s/>", prefix, modeCmdName(mode), mediaDir),
			fmt.Sprintf("• Reply audio/VN/video/dokumen lalu ketik %s%s [62812xxx]", prefix, modeCmdName(mode)),
		}, "\n"))
		return
	}

	b.startCall(ev, targetNum, mode, src, false)
}

func modeCmdName(mode callMode) string {
	if mode == modeAudio {
		return "audplay"
	}
	return "vidplay"
}

func buildYTMediaSource(res *ytResult, logger zerolog.Logger, mode callMode) mediaSource {
	label := res.Title
	if res.Duration != "" && res.Duration != "-" {
		label = fmt.Sprintf("%s (%s)", res.Title, res.Duration)
	}
	logger.Info().
		Str("mode", string(mode)).
		Str("title", res.Title).
		Str("channel", res.Channel).
		Str("duration", res.Duration).
		Str("format", res.Format).
		Str("quality", res.Quality).
		Str("content_type", res.ContentType).
		Int("url_count", len(res.URLs)).
		Str("itags", extractItags(res.URLs)).
		Str("url", res.WebpageURL).
		Msg("YouTubeUltra stream siap")
	return mediaSource{
		urls:   res.URLs,
		label:  label,
		ytMeta: res,
	}
}

func (b *Bot) startCall(ev *events.Message, targetNum string, mode callMode, src mediaSource, keepTempOnPreFail bool) bool {
	b.dialMu.Lock()
	b.stopActive(true)

	if src.ytMeta != nil {
		pickCmd := "pilih"
		if mode == modeAudio {
			pickCmd = "piliha"
		}
		b.reply(ev.Info.Chat, fmt.Sprintf(
			"Memulai *%s* ke +%s\n*Judul:* %s\n*Channel:* %s\n*Durasi:* %s\n*Link:* %s\n\n_Salah media? Kirim %shangup lalu pakai %scari <judul> & %s <1-5>._",
			mode.label(), targetNum, src.ytMeta.Title, src.ytMeta.Channel, src.ytMeta.Duration, src.ytMeta.WebpageURL, prefix, prefix, pickCmd,
		))
	} else {
		b.reply(ev.Info.Chat, fmt.Sprintf("Memulai *%s* ke +%s\nMedia: %s", mode.label(), targetNum, src.label))
	}

	regList, _, regErr := b.checkRegisteredWhatsApp(context.Background(), []string{targetNum})
	if regErr != nil {
		b.dialMu.Unlock()
		if !keepTempOnPreFail && src.tempFile != "" {
			_ = os.Remove(src.tempFile)
		}
		b.logger.Warn().Err(regErr).Str("target", targetNum).Msg("Gagal cek status WA target")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal mengecek nomor +%s di WhatsApp: %s", targetNum, regErr.Error()))
		return false
	}
	if len(regList) == 0 {
		b.dialMu.Unlock()
		if !keepTempOnPreFail && src.tempFile != "" {
			_ = os.Remove(src.tempFile)
		}
		b.logger.Info().Str("target", targetNum).Msg("Nomor bukan no WA terdaftar")
		b.reply(ev.Info.Chat, fmt.Sprintf("Nomor *+%s* bukan no WA (tidak terdaftar di WhatsApp). Panggilan dibatalkan.", targetNum))
		return false
	}

	streamCtx, cancel := context.WithCancel(context.Background())
	call, err := b.caller.CallWithOptions(streamCtx, "+"+targetNum, meowcaller.CallOptions{
		Video: mode == modeVideo,
	})
	if err != nil {
		b.dialMu.Unlock()
		cancel()
		if !keepTempOnPreFail && src.tempFile != "" {
			_ = os.Remove(src.tempFile)
		}
		b.logger.Error().Err(err).Str("target", targetNum).Str("mode", string(mode)).Msg("CallWithOptions gagal")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal memulai %s: %s", mode.label(), err.Error()))
		return false
	}

	b.callMu.Lock()
	b.nextID++
	sess := &activeSession{
		id:        b.nextID,
		mode:      mode,
		target:    targetNum,
		label:     src.label,
		startedAt: time.Now(),
		call:      call,
		cancel:    cancel,
		tempFile:  src.tempFile,
		readyCh:   make(chan struct{}),
	}
	b.active = sess
	b.callMu.Unlock()
	b.dialMu.Unlock()

	if mode == modeVideo {
		call.OnVideoKeyframeRequest(func() {
			b.logger.Debug().Str("target", targetNum).Msg("Peer meminta keyframe video")
		})
	}

	call.OnReady(func() {
		sess.once.Do(func() {
			close(sess.readyCh)
			if mode == modeVideo {
				b.logger.Info().Str("target", targetNum).Msg("VC siap, mulai streaming video + audio")
				_ = call.SetVideoOrientation(0)
				go b.runVideoStream(streamCtx, sess, ev.Info.Chat, src.urls)
			} else {
				b.logger.Info().Str("target", targetNum).Msg("Voice Call siap, mulai streaming audio")
				go b.runAudioStream(streamCtx, sess, ev.Info.Chat, src.urls)
			}
		})
	})

	call.OnEnd(func(reason string) {
		b.logger.Info().Str("target", targetNum).Str("mode", string(mode)).Str("reason", reason).Msg("Panggilan berakhir")
		b.cleanupSession(sess.id, false)
	})

	go func() {
		timer := time.NewTimer(ringTimeout)
		defer timer.Stop()
		select {
		case <-sess.readyCh:
		case <-streamCtx.Done():
		case <-timer.C:
			if b.cleanupSession(sess.id, true) {
				b.logger.Warn().Str("target", targetNum).Str("mode", string(mode)).Msg("Timeout menunggu jawaban panggilan")
				b.reply(ev.Info.Chat, fmt.Sprintf("%s ke +%s tidak dijawab (timeout %s).", mode.label(), targetNum, ringTimeout))
			}
		}
	}()
	return true
}

// runVideoStream menjalankan satu proses ffmpeg dengan 2 output (POSIX: pipe:1 video + pipe:3 audio).
func (b *Bot) runVideoStream(ctx context.Context, sess *activeSession, notifyChat types.JID, urls []string) {
	if len(urls) == 0 {
		b.cleanupSession(sess.id, true)
		return
	}

	audioR, audioW, err := os.Pipe()
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal membuat pipe audio")
		b.cleanupSession(sess.id, true)
		return
	}

	args := []string{"-hide_banner", "-loglevel", "warning", "-nostdin"}
	audioMap := "0:a:0?"
	if len(urls) >= 2 {
		if isURL(urls[0]) {
			args = append(args, "-user_agent", yuUserAgent, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5", "-rw_timeout", "15000000")
		}
		args = append(args, "-probesize", "1M", "-analyzeduration", "1M", "-re", "-i", urls[0])
		if isURL(urls[1]) {
			args = append(args, "-user_agent", yuUserAgent, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5", "-rw_timeout", "15000000")
		}
		args = append(args, "-probesize", "1M", "-analyzeduration", "1M", "-i", urls[1])
		audioMap = "1:a:0?"
	} else {
		if isURL(urls[0]) {
			args = append(args, "-user_agent", yuUserAgent, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5", "-rw_timeout", "15000000")
		}
		args = append(args, "-re", "-i", urls[0])
	}

	args = append(args,
		"-map", "0:v:0",
		"-an",
		"-vf", "scale=w=min(854\\,iw):h=min(480\\,ih):force_original_aspect_ratio=decrease,scale=trunc(iw/2)*2:trunc(ih/2)*2,format=yuv420p",
		"-r", fmt.Sprintf("%d", videoFPS),
		"-g", fmt.Sprintf("%d", videoFPS),
		"-keyint_min", fmt.Sprintf("%d", videoFPS),
		"-sc_threshold", "0",
		"-c:v", "libx264",
		"-preset", "superfast",
		"-tune", "zerolatency",
		"-profile:v", "baseline",
		"-level", "3.1",
		"-bf", "0",
		"-b:v", "850k",
		"-maxrate", "1100k",
		"-bufsize", "1700k",
		"-x264-params", "repeat-headers=1:aud=1",
		"-threads", "0",
		"-f", "h264", "pipe:1",
		"-map", audioMap,
		"-vn",
	)
	if af := buildAudioFilter(audioPreset); af != "" {
		args = append(args, "-af", af)
	}
	args = append(args,
		"-ac", "1",
		"-ar", fmt.Sprintf("%d", meowcaller.SampleRate),
		"-f", "f32le", "pipe:3",
	)

	ffCtx, ffCancel := context.WithCancel(ctx)
	defer ffCancel()

	cmd := exec.CommandContext(ffCtx, "ffmpeg", args...)
	videoR, err := cmd.StdoutPipe()
	if err != nil {
		_ = audioR.Close()
		_ = audioW.Close()
		b.logger.Error().Err(err).Msg("Gagal membuka stdout pipe ffmpeg")
		b.cleanupSession(sess.id, true)
		return
	}
	stderrR, err := cmd.StderrPipe()
	if err != nil {
		_ = audioR.Close()
		_ = audioW.Close()
		b.logger.Error().Err(err).Msg("Gagal membuka stderr pipe ffmpeg")
		b.cleanupSession(sess.id, true)
		return
	}
	cmd.ExtraFiles = []*os.File{audioW}

	if err := cmd.Start(); err != nil {
		_ = audioR.Close()
		_ = audioW.Close()
		b.logger.Error().Err(err).Msg("Gagal menjalankan ffmpeg")
		b.reply(notifyChat, fmt.Sprintf("Gagal menjalankan ffmpeg: %s", err.Error()))
		b.cleanupSession(sess.id, true)
		return
	}
	_ = audioW.Close()

	stderrCol, doneStderr := startStderrCollector(stderrR, b.logger)
	pcm := newPCMSource(audioR, audioFrameSamples)
	player := sess.call.Play(pcm)
	b.callMu.Lock()
	if b.active != nil && b.active.id == sess.id {
		b.active.player = player
	}
	b.callMu.Unlock()

	frameDur := time.Second / time.Duration(videoFPS)
	streamH264(ctx, videoR, sess.call, frameDur, b.logger)
	_ = pcm.Close()
	waitDone(doneStderr, 2*time.Second)
	waitErr := cmd.Wait()

	if ctx.Err() == nil {
		if waitErr != nil {
			detail := stderrCol.String(waitErr.Error())
			b.logger.Error().Err(waitErr).Str("stderr", detail).Msg("ffmpeg berhenti dengan error")
			b.reply(notifyChat, fmt.Sprintf("ffmpeg error, VC diakhiri:\n%s", detail))
		} else {
			b.reply(notifyChat, "Streaming selesai, mengakhiri Video Call.")
		}
		b.cleanupSession(sess.id, true)
	}
}

// runAudioStream hanya menggunakan stdout (pipe:1) tanpa ExtraFiles sehingga lintas platform.
func (b *Bot) runAudioStream(ctx context.Context, sess *activeSession, notifyChat types.JID, urls []string) {
	if len(urls) == 0 {
		b.cleanupSession(sess.id, true)
		return
	}
	srcURL := urls[0]
	if len(urls) >= 2 {
		srcURL = urls[1]
	}

	args := []string{"-hide_banner", "-loglevel", "warning", "-nostdin"}
	if isURL(srcURL) {
		args = append(args, "-user_agent", yuUserAgent, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5", "-rw_timeout", "15000000")
	}
	args = append(args,
		"-i", srcURL,
		"-map", "0:a:0",
		"-vn",
	)
	if af := buildAudioFilter(audioPreset); af != "" {
		args = append(args, "-af", af)
	}
	args = append(args,
		"-ac", "1",
		"-ar", fmt.Sprintf("%d", meowcaller.SampleRate),
		"-f", "f32le", "pipe:1",
	)

	ffCtx, ffCancel := context.WithCancel(ctx)
	defer ffCancel()

	cmd := exec.CommandContext(ffCtx, "ffmpeg", args...)
	audioR, err := cmd.StdoutPipe()
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal membuka stdout pipe ffmpeg (audio)")
		b.cleanupSession(sess.id, true)
		return
	}
	stderrR, err := cmd.StderrPipe()
	if err != nil {
		b.logger.Error().Err(err).Msg("Gagal membuka stderr pipe ffmpeg (audio)")
		b.cleanupSession(sess.id, true)
		return
	}

	if err := cmd.Start(); err != nil {
		b.logger.Error().Err(err).Msg("Gagal menjalankan ffmpeg (audio)")
		b.reply(notifyChat, fmt.Sprintf("Gagal menjalankan ffmpeg: %s", err.Error()))
		b.cleanupSession(sess.id, true)
		return
	}

	stderrCol, doneStderr := startStderrCollector(stderrR, b.logger)
	pcm := newPCMSource(audioR, audioFrameSamples)
	player := sess.call.Play(pcm)
	b.callMu.Lock()
	if b.active != nil && b.active.id == sess.id {
		b.active.player = player
	}
	b.callMu.Unlock()

	select {
	case <-pcm.Done():
		if ctx.Err() == nil {
			waitTimer := time.NewTimer(400 * time.Millisecond)
			select {
			case <-waitTimer.C:
			case <-ctx.Done():
			}
			waitTimer.Stop()
		}
	case <-ctx.Done():
		ffCancel()
	}

	_ = pcm.Close()
	waitDone(doneStderr, 2*time.Second)
	waitErr := cmd.Wait()

	if ctx.Err() == nil {
		if waitErr != nil {
			detail := stderrCol.String(waitErr.Error())
			b.logger.Error().Err(waitErr).Str("stderr", detail).Msg("ffmpeg audio berhenti dengan error")
			b.reply(notifyChat, fmt.Sprintf("ffmpeg error, panggilan diakhiri:\n%s", detail))
		} else {
			b.reply(notifyChat, "Streaming audio selesai, mengakhiri panggilan.")
		}
		b.cleanupSession(sess.id, true)
	}
}

func buildAudioFilter(preset string) string {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "raw", "off":
		return ""
	case "vocal":
		return fmt.Sprintf(
			"aresample=%d,aformat=channel_layouts=mono,volume=-1.5dB,highpass=f=110,equalizer=f=280:t=q:w=1.2:g=-3.5,equalizer=f=3000:t=q:w=1.0:g=4,equalizer=f=5800:t=q:w=1.2:g=2.5,alimiter=limit=0.89:level=0",
			meowcaller.SampleRate,
		)
	default:
		return fmt.Sprintf(
			"aresample=%d,aformat=channel_layouts=mono,volume=-1.5dB,highpass=f=90,equalizer=f=250:t=q:w=1.2:g=-3,equalizer=f=3200:t=q:w=1.0:g=3,equalizer=f=6000:t=q:w=1.2:g=3.5,alimiter=limit=0.89:level=0",
			meowcaller.SampleRate,
		)
	}
}

type stderrCollector struct {
	mu    sync.Mutex
	lines []string
}

func (c *stderrCollector) String(fallback string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.lines) == 0 {
		return fallback
	}
	return strings.Join(c.lines, "\n")
}

func startStderrCollector(r io.Reader, logger zerolog.Logger) (*stderrCollector, <-chan struct{}) {
	col := &stderrCollector{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			logger.Warn().Str("ffmpeg", line).Msg("ffmpeg")
			col.mu.Lock()
			col.lines = append(col.lines, line)
			if len(col.lines) > 8 {
				col.lines = col.lines[len(col.lines)-8:]
			}
			col.mu.Unlock()
		}
	}()
	return col, done
}

func waitDone(done <-chan struct{}, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (b *Bot) cleanupSession(id uint64, hangup bool) bool {
	b.callMu.Lock()
	if b.active == nil || b.active.id != id {
		b.callMu.Unlock()
		return false
	}
	sess := b.active
	b.active = nil
	b.callMu.Unlock()

	sess.cancel()
	if sess.player != nil {
		sess.player.Stop()
	}
	if hangup && sess.call != nil {
		_ = sess.call.Hangup()
	}
	if sess.tempFile != "" {
		_ = os.Remove(sess.tempFile)
	}
	return true
}

func (b *Bot) stopActive(hangup bool) bool {
	b.callMu.Lock()
	if b.active == nil {
		b.callMu.Unlock()
		return false
	}
	id := b.active.id
	b.callMu.Unlock()
	return b.cleanupSession(id, hangup)
}

type ytSearchItem struct {
	Title    string
	Channel  string
	Duration string
	URL      string
}

type ytResult struct {
	Title       string
	Channel     string
	Duration    string
	WebpageURL  string
	Format      string
	Quality     string
	ContentType string
	URLs        []string
}

type yuOembedResp struct {
	Ok      bool          `json:"ok"`
	Message string        `json:"message"`
	Data    *yuOembedData `json:"data"`
}

type yuOembedData struct {
	VideoID      string `json:"videoId"`
	Title        string `json:"title"`
	AuthorName   string `json:"authorName"`
	AuthorURL    string `json:"authorUrl"`
	ProviderName string `json:"providerName"`
	ThumbnailURL string `json:"thumbnailUrl"`
}

type yuJobMeta struct {
	Title    string          `json:"title"`
	Channel  string          `json:"channel"`
	Duration json.RawMessage `json:"duration"`
}

type yuJob struct {
	ID             string          `json:"id"`
	VideoID        string          `json:"videoId"`
	State          string          `json:"state"`
	Format         string          `json:"format"`
	Quality        json.RawMessage `json:"quality"`
	Extension      string          `json:"extension"`
	DirectDownload bool            `json:"directDownload"`
	Message        string          `json:"message"`
	Metadata       yuJobMeta       `json:"metadata"`
}

type ytTextField struct {
	SimpleText string `json:"simpleText"`
	Runs       []struct {
		Text string `json:"text"`
	} `json:"runs"`
}

func (t ytTextField) text() string {
	if s := strings.TrimSpace(t.SimpleText); s != "" {
		return s
	}
	var b strings.Builder
	for _, r := range t.Runs {
		b.WriteString(r.Text)
	}
	return strings.TrimSpace(b.String())
}

func searchKey(chat types.JID, senderNum string, senderJID types.JID) string {
	who := senderNum
	if who == "" {
		who = senderJID.String()
	}
	return chat.String() + "|" + who
}

func (b *Bot) handleVidSearch(ctx context.Context, ev *events.Message, senderNum string, args []string) {
	query := strings.TrimSpace(strings.Join(args, " "))
	if query == "" {
		b.reply(ev.Info.Chat, fmt.Sprintf("Pakai: %scari <judul lagu/video>", prefix))
		return
	}
	b.reply(ev.Info.Chat, fmt.Sprintf("Mencari 5 video teratas untuk *%s*...", query))
	items, err := searchYouTube(ctx, query)
	if err != nil {
		b.logger.Error().Err(err).Str("query", query).Msg("YouTube search gagal")
		b.reply(ev.Info.Chat, fmt.Sprintf("Gagal mencari video:\n%s", err.Error()))
		return
	}

	now := time.Now()
	b.searchMu.Lock()
	for k, v := range b.lastSearch {
		if now.Sub(v.updatedAt) > searchTTL {
			delete(b.lastSearch, k)
		}
	}
	b.lastSearch[searchKey(ev.Info.Chat, senderNum, ev.Info.Sender)] = searchEntry{
		items:     items,
		updatedAt: now,
	}
	b.searchMu.Unlock()

	lines := []string{fmt.Sprintf("*Hasil pencarian:* %s", query), ""}
	for i, it := range items {
		lines = append(lines, fmt.Sprintf("%d. *%s*\n   %s • %s", i+1, it.Title, it.Channel, it.Duration))
	}
	lines = append(lines,
		"",
		fmt.Sprintf("• Video Call: *%spilih <1-%d> [628xxx]*", prefix, len(items)),
		fmt.Sprintf("• Voice Call: *%spiliha <1-%d> [628xxx]*", prefix, len(items)),
	)
	b.reply(ev.Info.Chat, strings.Join(lines, "\n"))
}

func (b *Bot) handlePick(ctx context.Context, ev *events.Message, senderNum string, args []string, mode callMode) {
	if len(args) == 0 {
		cmdName := "pilih"
		if mode == modeAudio {
			cmdName = "piliha"
		}
		b.reply(ev.Info.Chat, fmt.Sprintf("Pakai: %s%s <1-5> [628xxx]", prefix, cmdName))
		return
	}
	idx, err := strconv.Atoi(args[0])
	if err != nil || idx < 1 {
		b.reply(ev.Info.Chat, "Angka pilihan tidak valid.")
		return
	}

	key := searchKey(ev.Info.Chat, senderNum, ev.Info.Sender)
	b.searchMu.Lock()
	entry, ok := b.lastSearch[key]
	b.searchMu.Unlock()
	if !ok || len(entry.items) == 0 || time.Since(entry.updatedAt) > searchTTL {
		b.reply(ev.Info.Chat, fmt.Sprintf("Belum ada hasil pencarian aktif milikmu. Kirim %scari <judul> dulu.", prefix))
		return
	}
	if idx > len(entry.items) {
		b.reply(ev.Info.Chat, fmt.Sprintf("Pilihan harus 1 sampai %d.", len(entry.items)))
		return
	}

	chosen := entry.items[idx-1]
	newArgs := []string{chosen.URL}
	if len(args) >= 2 && isPhoneArg(args[1], true, false) {
		newArgs = []string{args[1], chosen.URL}
	}
	b.handleCallCommand(ctx, ev, senderNum, newArgs, mode)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func yuRequest(ctx context.Context, method, rawURL string, headers map[string]string, body []byte, maxRead int64, tries int) (int, http.Header, []byte, error) {
	if tries < 1 {
		tries = 1
	}
	if maxRead <= 0 {
		maxRead = 256 * 1024
	}
	for i := 1; ; i++ {
		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("User-Agent", yuUserAgent)
		req.Header.Set("Accept-Language", yuAcceptLang)
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := yuNoRedirectClient.Do(req)
		if err != nil {
			if ctx.Err() != nil || i >= tries {
				return 0, nil, nil, err
			}
			if sleepErr := sleepCtx(ctx, time.Duration(i)*time.Second); sleepErr != nil {
				return 0, nil, nil, sleepErr
			}
			continue
		}

		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxRead))
		hdr := resp.Header.Clone()
		_ = resp.Body.Close()

		status := resp.StatusCode
		if (status != 429 && status != 502 && status != 503 && status != 504) || i >= tries {
			return status, hdr, data, nil
		}

		wait := time.Duration(i) * 1500 * time.Millisecond
		if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
			if sec, convErr := strconv.ParseFloat(ra, 64); convErr == nil && sec > 0 {
				wait = time.Duration(sec * float64(time.Second))
			}
		}
		if wait > 10*time.Second {
			return status, hdr, data, nil
		}
		if sleepErr := sleepCtx(ctx, wait); sleepErr != nil {
			return 0, nil, nil, sleepErr
		}
	}
}

func extractYTVideoID(input string) (string, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return "", errors.New("url atau video id kosong")
	}
	if ytIDRe.MatchString(raw) {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("url atau video id tidak valid")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("protokol url tidak valid")
	}
	host := strings.ToLower(u.Hostname())
	var id string
	switch host {
	case "youtu.be", "www.youtu.be":
		parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		if len(parts) > 0 {
			id = parts[0]
		}
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com":
		if u.Path == "/watch" {
			id = u.Query().Get("v")
		} else if m := ytPathRe.FindStringSubmatch(u.Path); len(m) >= 2 {
			id = m[1]
		}
	}
	if ytIDRe.MatchString(id) {
		return id, nil
	}
	return "", errors.New("url youtube tidak valid")
}

func rawToString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return strings.TrimSpace(str)
	}
	return strings.Trim(s, `"`)
}

func rawToFloat(raw json.RawMessage) float64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(str), 64); err == nil {
			return v
		}
	}
	return 0
}

func isJSONContentType(h http.Header) bool {
	return strings.Contains(strings.ToLower(h.Get("Content-Type")), "json")
}

func extractHTMLTitle(body []byte) string {
	m := htmlTitleRe.FindSubmatch(body)
	if len(m) < 2 {
		return ""
	}
	t := html.UnescapeString(string(m[1]))
	return strings.TrimSpace(strings.Join(strings.Fields(t), " "))
}

func extractYUErrorMsg(body []byte, status int) string {
	var msgResp struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &msgResp) == nil && strings.TrimSpace(msgResp.Message) != "" {
		return strings.TrimSpace(msgResp.Message)
	}
	return fmt.Sprintf("HTTP %d", status)
}

func fetchYUOembed(ctx context.Context, videoID string) (*yuOembedData, error) {
	watchURL := "https://www.youtube.com/watch?v=" + videoID
	endpoint := yuBaseURL + "/api/oembed?url=" + url.QueryEscape(watchURL)
	status, hdr, body, err := yuRequest(ctx, http.MethodGet, endpoint, map[string]string{
		"Accept": "application/json",
	}, nil, 256*1024, 3)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("info: HTTP %d", status)
	}
	if !isJSONContentType(hdr) {
		return nil, errors.New("info: response bukan JSON")
	}
	var resp yuOembedResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("info: JSON invalid (%w)", err)
	}
	if !resp.Ok || resp.Data == nil {
		return nil, fmt.Errorf("info: %s", firstNonEmpty(resp.Message, "data kosong"))
	}
	return resp.Data, nil
}

func resolveYUDownloadURL(ctx context.Context, jobID string) (downloadURL, proxyURL, contentType string, err error) {
	proxyURL = yuBaseURL + "/api/download/jobs/" + url.PathEscape(jobID) + "/file"
	current := proxyURL

	for hop := 0; hop < 5; hop++ {
		parsed, parseErr := url.Parse(current)
		if parseErr != nil {
			return "", "", "", fmt.Errorf("resolve: url invalid (%w)", parseErr)
		}
		isUltra := strings.EqualFold(parsed.Scheme, "https") && yuHostRe.MatchString(parsed.Hostname())

		if isUltra {
			status, hdr, body, reqErr := yuRequest(ctx, http.MethodGet, current, map[string]string{
				"Range": "bytes=0-15",
			}, nil, 64*1024, 2)
			if reqErr != nil {
				return "", "", "", reqErr
			}

			if (status == 301 || status == 302 || status == 303 || status == 307 || status == 308) && hdr.Get("Location") != "" {
				loc, locErr := parsed.Parse(hdr.Get("Location"))
				if locErr != nil {
					return "", "", "", fmt.Errorf("resolve: redirect location invalid (%w)", locErr)
				}
				current = loc.String()
				continue
			}

			ct := strings.TrimSpace(strings.Split(hdr.Get("Content-Type"), ";")[0])
			ctLow := strings.ToLower(ct)
			if strings.Contains(ctLow, "html") {
				pageTitle := firstNonEmpty(extractHTMLTitle(body), "bukan file media")
				return "", "", "", fmt.Errorf("resolve: server mengembalikan HTML (%s)", pageTitle)
			}
			if strings.Contains(ctLow, "json") {
				return "", "", "", fmt.Errorf("resolve: server mengembalikan JSON (%s)", extractYUErrorMsg(body, status))
			}

			if status == http.StatusOK || status == http.StatusPartialContent {
				return current, proxyURL, ct, nil
			}
			return "", "", "", fmt.Errorf("resolve: HTTP %d", status)
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if reqErr != nil {
			return "", "", "", reqErr
		}
		req.Header.Set("User-Agent", yuUserAgent)
		req.Header.Set("Accept-Language", yuAcceptLang)
		req.Header.Set("Range", "bytes=0-15")

		resp, doErr := yuMediaClient.Do(req)
		if doErr != nil {
			return "", "", "", doErr
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		ct := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return "", "", "", fmt.Errorf("media: HTTP %d", resp.StatusCode)
		}
		ctLow := strings.ToLower(ct)
		if !strings.HasPrefix(ctLow, "video/") && !strings.HasPrefix(ctLow, "audio/") {
			return "", "", "", fmt.Errorf("media: content-type bukan video/audio (%s)", firstNonEmpty(ct, "kosong"))
		}
		return current, proxyURL, ct, nil
	}

	return "", "", "", errors.New("resolve: terlalu banyak redirect")
}

func extractYTInitialData(page string) string {
	markers := []string{
		"var ytInitialData = ",
		`window["ytInitialData"] = `,
		"window['ytInitialData'] = ",
		"var ytInitialData=",
	}
	for _, marker := range markers {
		idx := strings.Index(page, marker)
		if idx < 0 {
			continue
		}
		rest := strings.TrimLeft(page[idx+len(marker):], " \t\r\n")
		if strings.HasPrefix(rest, "{") {
			return rest
		}
	}
	return ""
}

func parseYTSearchResults(rawJSON string, limit int) []ytSearchItem {
	var root struct {
		Contents struct {
			TwoColumnSearchResultsRenderer struct {
				PrimaryContents struct {
					SectionListRenderer struct {
						Contents []struct {
							ItemSectionRenderer struct {
								Contents []struct {
									VideoRenderer *struct {
										VideoID        string      `json:"videoId"`
										Title          ytTextField `json:"title"`
										OwnerText      ytTextField `json:"ownerText"`
										LongBylineText ytTextField `json:"longBylineText"`
										LengthText     ytTextField `json:"lengthText"`
									} `json:"videoRenderer"`
								} `json:"contents"`
							} `json:"itemSectionRenderer"`
						} `json:"contents"`
					} `json:"sectionListRenderer"`
				} `json:"primaryContents"`
			} `json:"twoColumnSearchResultsRenderer"`
		} `json:"contents"`
	}
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	if err := dec.Decode(&root); err != nil {
		return nil
	}

	var items []ytSearchItem
	for _, sec := range root.Contents.TwoColumnSearchResultsRenderer.PrimaryContents.SectionListRenderer.Contents {
		for _, c := range sec.ItemSectionRenderer.Contents {
			vr := c.VideoRenderer
			if vr == nil || !ytIDRe.MatchString(vr.VideoID) {
				continue
			}
			ch := firstNonEmpty(vr.OwnerText.text(), vr.LongBylineText.text(), "-")
			dur := firstNonEmpty(vr.LengthText.text(), "LIVE/?")
			items = append(items, ytSearchItem{
				Title:    firstNonEmpty(vr.Title.text(), "(Tanpa judul)"),
				Channel:  ch,
				Duration: dur,
				URL:      "https://www.youtube.com/watch?v=" + vr.VideoID,
			})
			if len(items) >= limit {
				return items
			}
		}
	}
	return items
}

func searchYouTube(ctx context.Context, query string) ([]ytSearchItem, error) {
	tctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	searchURL := "https://www.youtube.com/results?search_query=" + url.QueryEscape(query) + "&hl=id&gl=ID"
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", yuSearchUA)
	req.Header.Set("Accept-Language", yuAcceptLang)

	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("youtube search HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}

	rawJSON := extractYTInitialData(string(body))
	if rawJSON == "" {
		return nil, errors.New("ytInitialData tidak ditemukan di halaman pencarian YouTube")
	}

	items := parseYTSearchResults(rawJSON, 5)
	if len(items) == 0 {
		return nil, errors.New("tidak ada hasil ditemukan")
	}
	return items, nil
}

func resolveYouTube(ctx context.Context, query string, audioOnly bool) (*ytResult, error) {
	var fallbackTitle, fallbackChannel, fallbackDur string
	videoID, idErr := extractYTVideoID(query)
	if idErr != nil {
		if isURL(query) {
			return nil, idErr
		}
		items, err := searchYouTube(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("gagal mencari video %q: %w", query, err)
		}
		top := items[0]
		videoID, idErr = extractYTVideoID(top.URL)
		if idErr != nil {
			return nil, fmt.Errorf("videoId hasil pencarian tidak valid: %w", idErr)
		}
		fallbackTitle = top.Title
		fallbackChannel = top.Channel
		if top.Duration != "LIVE/?" {
			fallbackDur = top.Duration
		}
	}

	requestedFormat := "mp4"
	requestedQuality := strings.ToLower(strings.TrimSpace(yuVideoQuality))
	if !yuValidQualities[requestedQuality] {
		requestedQuality = "720"
	}
	if audioOnly {
		requestedFormat = strings.ToLower(strings.TrimSpace(yuAudioFormat))
		if !yuValidFormats[requestedFormat] {
			requestedFormat = "m4a"
		}
		requestedQuality = "best"
	}

	tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	payload, err := json.Marshal(map[string]string{
		"videoId": videoID,
		"format":  requestedFormat,
		"quality": requestedQuality,
	})
	if err != nil {
		return nil, err
	}

	status, hdr, body, err := yuRequest(tctx, http.MethodPost, yuBaseURL+"/api/download/jobs", map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"Origin":       yuBaseURL,
		"Referer":      yuBaseURL + "/id/",
	}, payload, 256*1024, 3)
	if err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusAccepted {
		return nil, fmt.Errorf("start: %s", extractYUErrorMsg(body, status))
	}
	if !isJSONContentType(hdr) {
		return nil, errors.New("start: response bukan JSON")
	}

	var job yuJob
	if err := json.Unmarshal(body, &job); err != nil {
		return nil, fmt.Errorf("start: JSON invalid (%w)", err)
	}
	if strings.TrimSpace(job.ID) == "" {
		return nil, errors.New("start: job id tidak ditemukan")
	}

	deadline := time.Now().Add(yuPollDeadline)
	currentID := job.ID
	for job.State == "preparing" {
		if time.Now().After(deadline) {
			return nil, errors.New("polling: waktu tunggu habis (maks 60 detik)")
		}
		if err := sleepCtx(tctx, yuPollInterval); err != nil {
			return nil, err
		}

		pollURL := yuBaseURL + "/api/download/jobs/" + url.PathEscape(currentID)
		pStatus, pHdr, pBody, pErr := yuRequest(tctx, http.MethodGet, pollURL, map[string]string{
			"Accept":        "application/json",
			"Cache-Control": "no-cache",
		}, nil, 256*1024, 3)
		if pErr != nil {
			return nil, fmt.Errorf("polling: %w", pErr)
		}
		if pStatus != http.StatusOK {
			return nil, fmt.Errorf("polling: %s", extractYUErrorMsg(pBody, pStatus))
		}
		if !isJSONContentType(pHdr) {
			return nil, errors.New("polling: response bukan JSON")
		}
		var nextJob yuJob
		if err := json.Unmarshal(pBody, &nextJob); err != nil {
			return nil, fmt.Errorf("polling: JSON invalid (%w)", err)
		}
		job = nextJob
		if strings.TrimSpace(job.ID) != "" {
			currentID = job.ID
		}
	}

	if job.State != "ready" {
		return nil, fmt.Errorf("download: %s", firstNonEmpty(job.Message, "state "+job.State))
	}

	finalJobID := firstNonEmpty(job.ID, currentID)
	var (
		downloadURL string
		contentType string
		resolveErr  error
		oembed      *yuOembedData
		wg          sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		var rErr error
		downloadURL, _, contentType, rErr = resolveYUDownloadURL(tctx, finalJobID)
		resolveErr = rErr
	}()
	go func() {
		defer wg.Done()
		if d, oErr := fetchYUOembed(tctx, videoID); oErr == nil {
			oembed = d
		}
	}()
	wg.Wait()

	if resolveErr != nil {
		return nil, resolveErr
	}

	var oembedTitle, oembedAuthor string
	if oembed != nil {
		oembedTitle = oembed.Title
		oembedAuthor = oembed.AuthorName
	}
	resVideoID := firstNonEmpty(job.VideoID, videoID)
	durSec := rawToFloat(job.Metadata.Duration)
	dur := ""
	if durSec > 0 {
		dur = fmtDuration(durSec)
	}
	actualQuality := rawToString(job.Quality)
	actualFormat := firstNonEmpty(job.Extension, job.Format, requestedFormat)

	return &ytResult{
		Title:       firstNonEmpty(job.Metadata.Title, oembedTitle, fallbackTitle, "(Tanpa judul)"),
		Channel:     firstNonEmpty(job.Metadata.Channel, oembedAuthor, fallbackChannel, "-"),
		Duration:    firstNonEmpty(dur, fallbackDur, "-"),
		WebpageURL:  "https://www.youtube.com/watch?v=" + resVideoID,
		Format:      actualFormat,
		Quality:     actualQuality,
		ContentType: contentType,
		URLs:        []string{downloadURL},
	}, nil
}

// --- Path Media Lokal (terbatas di dalam mediaDir) ---

func resolveLocalMediaPath(raw string) (absPath string, isVideo bool, matched bool, err error) {
	cleanInput := strings.Trim(strings.TrimSpace(raw), `"'`)
	if cleanInput == "" {
		return "", false, false, nil
	}
	if strings.HasPrefix(strings.ToLower(cleanInput), "file://") {
		return "", false, true, fmt.Errorf("skema file:// tidak diizinkan; taruh file di folder %s/", mediaDir)
	}

	baseAbs, err := filepath.Abs(mediaDir)
	if err != nil {
		if looksLikeLocalPath(cleanInput, mediaDir) {
			return "", false, true, err
		}
		return "", false, false, nil
	}
	baseName := filepath.Base(baseAbs)
	looksPath := looksLikeLocalPath(cleanInput, baseName)

	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		baseReal = baseAbs
	}

	var candidate string
	if filepath.IsAbs(cleanInput) {
		candidate = filepath.Clean(cleanInput)
	} else {
		candidate = filepath.Join(baseReal, cleanInput)
		if _, statErr := os.Stat(candidate); errors.Is(statErr, os.ErrNotExist) {
			for _, sep := range []string{"/", `\`} {
				pfx := strings.ToLower(baseName + sep)
				if strings.HasPrefix(strings.ToLower(cleanInput), pfx) {
					alt := filepath.Join(baseReal, cleanInput[len(pfx):])
					if _, altErr := os.Stat(alt); altErr == nil {
						candidate = alt
					}
					break
				}
			}
		}
	}

	targetAbs, err := filepath.Abs(candidate)
	if err != nil {
		if looksPath {
			return "", false, true, errors.New("path media tidak valid")
		}
		return "", false, false, nil
	}

	if !isWithinDir(baseReal, targetAbs) && !isWithinDir(baseAbs, targetAbs) {
		if looksPath {
			return "", false, true, fmt.Errorf("akses ditolak: path harus berada di dalam folder %s/", mediaDir)
		}
		return "", false, false, nil
	}

	fi, err := os.Stat(targetAbs)
	if err != nil {
		if looksPath {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, true, fmt.Errorf("file lokal tidak ditemukan di folder %s/: %s", mediaDir, cleanInput)
			}
			return "", false, true, fmt.Errorf("gagal membaca file lokal: %w", err)
		}
		return "", false, false, nil
	}
	if fi.IsDir() {
		if looksPath {
			return "", false, true, fmt.Errorf("path adalah folder, bukan file media: %s", cleanInput)
		}
		return "", false, false, nil
	}

	targetReal, err := filepath.EvalSymlinks(targetAbs)
	if err != nil {
		return "", false, true, fmt.Errorf("gagal memvalidasi path file: %w", err)
	}
	if !isWithinDir(baseReal, targetReal) {
		return "", false, true, fmt.Errorf("akses ditolak: symlink mengarah ke luar folder %s/", mediaDir)
	}

	ext := strings.ToLower(filepath.Ext(targetReal))
	if videoExts[ext] {
		return targetReal, true, true, nil
	}
	if audioExts[ext] {
		return targetReal, false, true, nil
	}
	if looksPath {
		return "", false, true, fmt.Errorf("ekstensi file tidak didukung: %s", ext)
	}
	return "", false, false, nil
}

func looksLikeLocalPath(s, baseName string) bool {
	if filepath.IsAbs(s) {
		return true
	}
	if len(s) >= 3 && isASCIIAlpha(s[0]) && s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return true
	}
	for _, pfx := range []string{"/", `\`, "./", "../", `.\`, `..\`, "~/"} {
		if strings.HasPrefix(s, pfx) {
			return true
		}
	}
	low := strings.ToLower(s)
	lowBase := strings.ToLower(baseName)
	if low == lowBase || strings.HasPrefix(low, lowBase+"/") || strings.HasPrefix(low, lowBase+`\`) {
		return true
	}
	ext := strings.ToLower(filepath.Ext(s))
	return videoExts[ext] || audioExts[ext]
}

func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// --- Media Reply (Video, Audio/VN, Dokumen Media) ---

type mediaKind string

const (
	kindVideo    mediaKind = "video"
	kindAudio    mediaKind = "audio"
	kindDocument mediaKind = "document"
)

type replyMedia struct {
	kind     mediaKind
	video    *waE2E.VideoMessage
	audio    *waE2E.AudioMessage
	doc      *waE2E.DocumentMessage
	fileLen  uint64
	mime     string
	fileName string
	isVideo  bool
	label    string
}

func extractReplyMedia(msg *waE2E.Message) (*replyMedia, error) {
	if vm := msg.GetVideoMessage(); vm != nil {
		return &replyMedia{
			kind:    kindVideo,
			video:   vm,
			fileLen: vm.GetFileLength(),
			mime:    vm.GetMimetype(),
			isVideo: true,
			label:   "Video",
		}, nil
	}
	if dm := msg.GetDocumentMessage(); dm != nil {
		return classifyDocMedia(dm)
	}
	quoted := msg.GetExtendedTextMessage().GetContextInfo().GetQuotedMessage()
	if quoted == nil {
		return nil, nil
	}
	if vm := quoted.GetVideoMessage(); vm != nil {
		return &replyMedia{
			kind:    kindVideo,
			video:   vm,
			fileLen: vm.GetFileLength(),
			mime:    vm.GetMimetype(),
			isVideo: true,
			label:   "Video Reply",
		}, nil
	}
	if am := quoted.GetAudioMessage(); am != nil {
		lbl := "Audio Reply"
		if am.GetPTT() {
			lbl = "Voice Note Reply"
		}
		return &replyMedia{
			kind:    kindAudio,
			audio:   am,
			fileLen: am.GetFileLength(),
			mime:    am.GetMimetype(),
			isVideo: false,
			label:   lbl,
		}, nil
	}
	if dm := quoted.GetDocumentMessage(); dm != nil {
		return classifyDocMedia(dm)
	}
	return nil, nil
}

func classifyDocMedia(dm *waE2E.DocumentMessage) (*replyMedia, error) {
	name := strings.TrimSpace(dm.GetFileName())
	mime := strings.TrimSpace(strings.Split(strings.ToLower(dm.GetMimetype()), ";")[0])
	ext := strings.ToLower(filepath.Ext(name))

	isVid := videoExts[ext] || strings.HasPrefix(mime, "video/")
	isAud := audioExts[ext] || strings.HasPrefix(mime, "audio/")
	if !isVid && !isAud {
		return nil, fmt.Errorf("dokumen bukan file audio/video yang didukung (%s)", firstNonEmpty(name, mime, "tidak dikenal"))
	}
	if name == "" {
		name = "Dokumen Media"
	}
	return &replyMedia{
		kind:     kindDocument,
		doc:      dm,
		fileLen:  dm.GetFileLength(),
		mime:     dm.GetMimetype(),
		fileName: name,
		isVideo:  isVid,
		label:    name,
	}, nil
}

func (b *Bot) downloadTempMedia(ctx context.Context, rm *replyMedia) (string, error) {
	if rm.fileLen > maxReplyMediaBytes {
		return "", fmt.Errorf("ukuran file terlalu besar (%.1f MB, maks %d MB)", float64(rm.fileLen)/(1024*1024), maxReplyMediaBytes/(1024*1024))
	}
	var data []byte
	var err error
	switch rm.kind {
	case kindVideo:
		data, err = b.wa.Download(ctx, rm.video)
	case kindAudio:
		data, err = b.wa.Download(ctx, rm.audio)
	case kindDocument:
		data, err = b.wa.Download(ctx, rm.doc)
	default:
		return "", errors.New("tipe media tidak didukung")
	}
	if err != nil {
		return "", err
	}
	if len(data) > maxReplyMediaBytes {
		return "", fmt.Errorf("ukuran file melebihi batas %d MB", maxReplyMediaBytes/(1024*1024))
	}

	ext := detectMediaExt(rm)
	path := filepath.Join(tmpDir, fmt.Sprintf("reply-%d%s", time.Now().UnixNano(), ext))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func detectMediaExt(rm *replyMedia) string {
	ext := strings.ToLower(filepath.Ext(rm.fileName))
	if videoExts[ext] || audioExts[ext] {
		return ext
	}
	mime := strings.TrimSpace(strings.Split(strings.ToLower(rm.mime), ";")[0])
	switch mime {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/x-m4a", "audio/m4a":
		return ".m4a"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/aac":
		return ".aac"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/webm":
		return ".weba"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/x-matroska":
		return ".mkv"
	case "video/quicktime":
		return ".mov"
	case "video/3gpp":
		return ".3gp"
	case "video/x-msvideo":
		return ".avi"
	}
	if rm.isVideo {
		return ".mp4"
	}
	return ".ogg"
}

func cleanOldTempFiles(logger zerolog.Logger) {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && (strings.HasPrefix(e.Name(), "reply-") || strings.HasPrefix(e.Name(), "thumb-")) {
			p := filepath.Join(tmpDir, e.Name())
			if err := os.Remove(p); err == nil {
				logger.Debug().Str("file", p).Msg("Sisa file tmp dibersihkan")
			}
		}
	}
}

// --- Helper Umum ---

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback, minVal, maxVal int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal || v > maxVal {
		return fallback
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func fmtDuration(sec float64) string {
	total := int(sec)
	if total <= 0 {
		return ""
	}
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func (b *Bot) defaultTarget(ctx context.Context, ev *events.Message, senderNum string) string {
	if ev.Info.IsFromMe {
		if !ev.Info.IsGroup {
			if n := b.resolvePN(ctx, ev.Info.Chat); n != "" {
				return n
			}
		}
		if b.wa.Store.ID != nil {
			return b.wa.Store.ID.User
		}
	}
	return senderNum
}

func (b *Bot) resolvePN(ctx context.Context, jid types.JID) string {
	if jid.IsEmpty() {
		return ""
	}
	if jid.Server == types.DefaultUserServer {
		return jid.User
	}
	if jid.Server == types.HiddenUserServer && b.wa.Store.LIDs != nil {
		if pn, err := b.wa.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pn.IsEmpty() {
			return pn.User
		}
	}
	return ""
}

func (b *Bot) reply(chat types.JID, text string) {
	if _, err := b.wa.SendMessage(context.Background(), chat, &waE2E.Message{
		Conversation: proto.String(text),
	}); err != nil {
		b.logger.Warn().Err(err).Msg("Gagal kirim balasan")
	}
}

func (b *Bot) isOwner(num string) bool {
	if num == "" {
		return false
	}
	b.ownersMu.RLock()
	defer b.ownersMu.RUnlock()
	return b.owners[num]
}

func (b *Bot) addOwner(num string) {
	b.ownersMu.Lock()
	b.owners[num] = true
	lines := make([]string, 0, len(b.owners))
	for k := range b.owners {
		lines = append(lines, k)
	}
	b.ownersMu.Unlock()
	sort.Strings(lines)
	_ = os.WriteFile(ownersFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func loadOwners() map[string]bool {
	m := make(map[string]bool)
	data, err := os.ReadFile(ownersFile)
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(data), "\n") {
		if n := normalizePhone(line); len(n) >= 8 {
			m[n] = true
		}
	}
	return m
}

func extractText(msg *waE2E.Message) string {
	if s := strings.TrimSpace(msg.GetConversation()); s != "" {
		return s
	}
	if s := strings.TrimSpace(msg.GetExtendedTextMessage().GetText()); s != "" {
		return s
	}
	if s := strings.TrimSpace(msg.GetImageMessage().GetCaption()); s != "" {
		return s
	}
	if s := strings.TrimSpace(msg.GetVideoMessage().GetCaption()); s != "" {
		return s
	}
	if s := strings.TrimSpace(msg.GetDocumentMessage().GetCaption()); s != "" {
		return s
	}
	return ""
}

func isURL(s string) bool {
	l := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://")
}

func isPhoneArg(raw string, allowPlainShort, hasMultipleArgs bool) bool {
	s := strings.TrimSpace(raw)
	if !phoneCharsRe.MatchString(s) {
		return false
	}
	d := digitsRe.ReplaceAllString(s, "")
	if len(d) < 8 || len(d) > 15 {
		return false
	}
	if strings.HasPrefix(s, "+") || strings.HasPrefix(d, "08") || strings.HasPrefix(d, "62") {
		return len(d) >= 9
	}
	if allowPlainShort {
		return true
	}
	return hasMultipleArgs && len(d) >= 10
}

func normalizePhone(s string) string {
	d := digitsRe.ReplaceAllString(strings.TrimSpace(s), "")
	if strings.HasPrefix(d, "08") {
		return "62" + d[1:]
	}
	return d
}

// --- PCM float32 AudioSource ---

type pcmSource struct {
	r        io.ReadCloser
	frames   int
	buf      []byte
	mu       sync.Mutex
	closed   bool
	done     chan struct{}
	doneOnce sync.Once
}

func newPCMSource(r io.ReadCloser, frames int) *pcmSource {
	if frames <= 0 {
		frames = 320
	}
	return &pcmSource{
		r:      r,
		frames: frames,
		buf:    make([]byte, frames*4),
		done:   make(chan struct{}),
	}
}

func (s *pcmSource) finish() {
	s.doneOnce.Do(func() {
		close(s.done)
	})
}

func (s *pcmSource) Done() <-chan struct{} {
	return s.done
}

func (s *pcmSource) ReadFrame() ([]float32, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.finish()
		return nil, io.EOF
	}
	r := s.r
	s.mu.Unlock()

	n, err := io.ReadFull(r, s.buf)
	if n == 0 {
		s.finish()
		if err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	out := make([]float32, s.frames)
	samples := n / 4
	for i := 0; i < samples; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(s.buf[i*4 : i*4+4]))
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		s.finish()
		return out, err
	}
	return out, nil
}

func (s *pcmSource) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	r := s.r
	s.mu.Unlock()
	s.finish()
	return r.Close()
}

// --- H.264 Annex-B Access Unit splitter ---

func findStartCode(b []byte, from int) (int, int) {
	for i := from; i+2 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if i > from && b[i-1] == 0 {
				return i - 1, 4
			}
			return i, 3
		}
	}
	return -1, 0
}

func streamH264(ctx context.Context, r io.Reader, call *meowcaller.Call, frameDur time.Duration, logger zerolog.Logger) {
	readBuf := make([]byte, 64*1024)
	var pending []byte
	var lastSPS []byte
	var lastPPS []byte
	var au bytes.Buffer
	hasVCL, hasSPS, hasPPS, started := false, false, false, false
	errLogged, sent, totalBytes := 0, 0, 0
	lastLog := time.Now()

	appendNAL := func(nal []byte) {
		au.Write(startCode4)
		au.Write(nal)
	}

	flush := func() bool {
		if !hasVCL || au.Len() == 0 {
			au.Reset()
			hasVCL, hasSPS, hasPPS = false, false, false
			return true
		}
		pkt := make([]byte, au.Len())
		copy(pkt, au.Bytes())
		au.Reset()
		hasVCL, hasSPS, hasPPS = false, false, false

		if err := call.SendVideoWithDuration(pkt, frameDur); err != nil {
			if errLogged < 5 {
				logger.Warn().Err(err).Int("frame", sent).Msg("SendVideoWithDuration gagal")
				errLogged++
			}
			return ctx.Err() == nil
		}
		sent++
		totalBytes += len(pkt)
		if sent == 1 {
			logger.Info().Int("bytes", len(pkt)).Msg("Keyframe video pertama terkirim ke VC")
		} else if time.Since(lastLog) >= 3*time.Second {
			logger.Info().Int("frames", sent).Int("kb", totalBytes/1024).Msg("Progress video")
			lastLog = time.Now()
		}
		return true
	}

	handleNAL := func(nal []byte) bool {
		if len(nal) == 0 {
			return true
		}
		switch nal[0] & 0x1F {
		case 9:
			if hasVCL {
				return flush()
			}
		case 7:
			if hasVCL && !flush() {
				return false
			}
			lastSPS = append(lastSPS[:0], nal...)
			appendNAL(nal)
			hasSPS = true
		case 8:
			lastPPS = append(lastPPS[:0], nal...)
			appendNAL(nal)
			hasPPS = true
		case 5:
			started = true
			if !hasSPS && len(lastSPS) > 0 {
				appendNAL(lastSPS)
				hasSPS = true
			}
			if !hasPPS && len(lastPPS) > 0 {
				appendNAL(lastPPS)
				hasPPS = true
			}
			appendNAL(nal)
			hasVCL = true
		case 1, 2, 3, 4:
			if !started {
				return true
			}
			appendNAL(nal)
			hasVCL = true
		}
		return true
	}

	for {
		if ctx.Err() != nil {
			return
		}
		n, err := r.Read(readBuf)
		if n > 0 {
			pending = append(pending, readBuf[:n]...)
			for {
				s1, l1 := findStartCode(pending, 0)
				if s1 < 0 {
					if len(pending) > 2*1024*1024 {
						pending = nil
					}
					break
				}
				s2, _ := findStartCode(pending, s1+l1)
				if s2 < 0 {
					if s1 > 0 {
						pending = append(pending[:0], pending[s1:]...)
					}
					break
				}
				if !handleNAL(pending[s1+l1 : s2]) {
					return
				}
				pending = append(pending[:0], pending[s2:]...)
			}
		}
		if err != nil {
			if ctx.Err() == nil {
				if len(pending) > 0 {
					if s1, l1 := findStartCode(pending, 0); s1 >= 0 && s1+l1 < len(pending) {
						_ = handleNAL(pending[s1+l1:])
					}
				}
				if hasVCL {
					_ = flush()
				}
				if !errors.Is(err, io.EOF) {
					logger.Warn().Err(err).Msg("Stream H.264 berhenti")
				}
			}
			return
		}
	}
}

func updateWAVersion(ctx context.Context, logger zerolog.Logger) {
	const fallbackRev = uint32(1059545064)
	rev := fetchLatestWARevision(ctx)
	if rev < fallbackRev {
		rev = fallbackRev
		logger.Warn().Uint32("rev", rev).Msg("Gagal ambil versi WA Web live, pakai fallback")
	}
	store.SetWAVersion(store.WAVersionContainer{2, 3000, rev})
	logger.Info().Msgf("Versi WA Web diset ke 2.3000.%d", rev)
}

func fetchLatestWARevision(ctx context.Context) uint32 {
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, "https://web.whatsapp.com/sw.js", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return 0
	}
	m := waRevRe.FindSubmatch(body)
	if len(m) < 2 {
		return 0
	}
	v, err := strconv.ParseUint(string(m[1]), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

func extractItags(urls []string) string {
	tags := make([]string, 0, len(urls))
	for _, u := range urls {
		if m := itagRe.FindStringSubmatch(u); len(m) >= 2 {
			tags = append(tags, m[1])
		} else {
			tags = append(tags, "?")
		}
	}
	return strings.Join(tags, ",")
}

// checkRegisteredWhatsApp memeriksa nomor mana saja yang terdaftar aktif di WhatsApp.
func (b *Bot) checkRegisteredWhatsApp(ctx context.Context, numbers []string) (registered []string, unregistered []string, err error) {
	if len(numbers) == 0 {
		return nil, nil, nil
	}
	queries := make([]string, len(numbers))
	for i, n := range numbers {
		queries[i] = "+" + n
	}

	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	resps, err := b.wa.IsOnWhatsApp(tctx, queries)
	if err != nil {
		return nil, nil, err
	}

	inMap := make(map[string]bool, len(resps))
	for _, r := range resps {
		qNorm := normalizePhone(r.Query)
		if qNorm == "" && !r.JID.IsEmpty() {
			qNorm = r.JID.User
		}
		if qNorm != "" {
			inMap[qNorm] = r.IsIn
		}
	}

	for _, n := range numbers {
		if inMap[n] {
			registered = append(registered, n)
		} else {
			unregistered = append(unregistered, n)
		}
	}
	return registered, unregistered, nil
}

// --- Helper Kirim & Edit Pesan (Anti-Spam Status) ---

func (b *Bot) replyWithID(chat types.JID, text string) types.MessageID {
	resp, err := b.wa.SendMessage(context.Background(), chat, &waE2E.Message{
		Conversation: proto.String(text),
	})
	if err != nil {
		b.logger.Warn().Err(err).Msg("Gagal kirim pesan status")
		return ""
	}
	return resp.ID
}

func (b *Bot) editMsg(chat types.JID, msgID types.MessageID, text string) {
	if msgID == "" {
		return
	}
	edit := b.wa.BuildEdit(chat, msgID, &waE2E.Message{
		Conversation: proto.String(text),
	})
	if _, err := b.wa.SendMessage(context.Background(), chat, edit); err != nil {
		b.logger.Warn().Err(err).Msg("Gagal edit pesan status")
	}
}

// --- Multi-Call Berurutan Custom (Voice / Video + Media YT / Lokal / Reply) ---

type multiCallResult struct {
	Number    string
	Status    string
	RingAfter string
	AnswerIn  string
	CallDur   string
}

func (b *Bot) stopMultiCall() bool {
	b.multiMu.Lock()
	cancel := b.multiCancel
	b.multiCancel = nil
	b.multiMu.Unlock()
	if cancel != nil {
		cancel()
		b.stopActive(true)
		return true
	}
	return false
}

// parseMultiCallInput memisahkan daftar nomor target (termasuk nomor berulang/redial) dan query media.
func parseMultiCallInput(rawText string) (targets []string, query string) {
	lines := strings.Split(rawText, "\n")
	if len(lines) == 0 {
		return nil, ""
	}
	firstParts := strings.Fields(lines[0])
	if len(firstParts) > 1 {
		lines[0] = strings.Join(firstParts[1:], " ")
	} else {
		lines[0] = ""
	}

	var queryLines []string

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		tokens := strings.FieldsFunc(line, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ',' || r == ';'
		})
		allNumbers := len(tokens) > 0
		var lineNums []string
		for _, tok := range tokens {
			d := digitsRe.ReplaceAllString(tok, "")
			if phoneCharsRe.MatchString(tok) && len(d) >= 8 && len(d) <= 15 {
				lineNums = append(lineNums, normalizePhone(tok))
			} else {
				allNumbers = false
				break
			}
		}
		if allNumbers {
			targets = append(targets, lineNums...)
		} else {
			queryLines = append(queryLines, line)
		}
	}

	query = strings.TrimSpace(strings.Join(queryLines, " "))
	return targets, query
}

func (b *Bot) handleMultiCall(ev *events.Message, _ []string, mode callMode) {
	rawText := extractText(ev.Message)
	targets, query := parseMultiCallInput(rawText)

	if len(targets) == 0 {
		cmdName := "multicall"
		if mode == modeVideo {
			cmdName = "multivc"
		}
		b.reply(ev.Info.Chat, strings.Join([]string{
			fmt.Sprintf("Format *%s%s*:", prefix, cmdName),
			fmt.Sprintf("• %s%s [judul/link YT | file lokal]", prefix, cmdName),
			"  6289602940662",
			"  6285894153969",
			fmt.Sprintf("• Atau reply audio/VN/video/dokumen lalu kirim %s%s + daftar nomor.", prefix, cmdName),
		}, "\n"))
		return
	}

	b.stopMultiCall()
	b.stopActive(true)

	ctx, cancel := context.WithCancel(context.Background())
	b.multiMu.Lock()
	b.multiCancel = cancel
	b.multiMu.Unlock()

	chat := ev.Info.Chat
	var src mediaSource
	hasMedia := false

	rm, rmErr := extractReplyMedia(ev.Message)
	if query != "" {
		if isURL(query) {
			b.reply(chat, fmt.Sprintf("Menyiapkan media YouTube untuk multi-call (%s)...", mode.label()))
			res, err := resolveYouTube(ctx, query, mode == modeAudio)
			if err != nil {
				cancel()
				b.reply(chat, fmt.Sprintf("Gagal ambil stream YouTube:\n%s", err.Error()))
				return
			}
			src = buildYTMediaSource(res, b.logger, mode)
			hasMedia = true
		} else if localPath, isVideoFile, matched, err := resolveLocalMediaPath(query); err != nil {
			cancel()
			b.reply(chat, err.Error())
			return
		} else if matched {
			if mode == modeVideo && !isVideoFile {
				mode = modeAudio
				b.reply(chat, "File lokal hanya berisi audio, multi-call beralih ke mode Voice Call.")
			}
			src = mediaSource{
				urls:    []string{localPath},
				label:   filepath.Base(localPath),
				isLocal: true,
			}
			hasMedia = true
		} else {
			b.reply(chat, fmt.Sprintf("Mencari stream YouTube untuk multi-call (%s): *%s*...", mode.label(), query))
			res, err := resolveYouTube(ctx, query, mode == modeAudio)
			if err != nil {
				cancel()
				b.reply(chat, fmt.Sprintf("Gagal ambil stream YouTube:\n%s", err.Error()))
				return
			}
			src = buildYTMediaSource(res, b.logger, mode)
			hasMedia = true
		}
	} else if rmErr != nil {
		cancel()
		b.reply(chat, rmErr.Error())
		return
	} else if rm != nil {
		if mode == modeVideo && !rm.isVideo {
			mode = modeAudio
			b.reply(chat, "Media reply berupa audio, multi-call beralih ke mode Voice Call.")
		}
		b.reply(chat, fmt.Sprintf("Mengunduh media reply (%s) untuk multi-call...", rm.label))
		path, err := b.downloadTempMedia(ctx, rm)
		if err != nil {
			cancel()
			b.reply(chat, fmt.Sprintf("Gagal membaca media reply: %s", err.Error()))
			return
		}
		src = mediaSource{
			urls:     []string{path},
			tempFile: path,
			label:    rm.label,
			isLocal:  true,
		}
		hasMedia = true
	}

	regTargets, nonWATargets, regErr := b.checkRegisteredWhatsApp(ctx, targets)
	if regErr != nil {
		cancel()
		if src.tempFile != "" {
			_ = os.Remove(src.tempFile)
		}
		b.reply(chat, fmt.Sprintf("Gagal mengecek nomor WA target:\n%s", regErr.Error()))
		return
	}

	var nonWAList []string
	seenNonWA := make(map[string]bool)
	for _, n := range nonWATargets {
		if !seenNonWA[n] {
			seenNonWA[n] = true
			nonWAList = append(nonWAList, n)
		}
	}

	if len(regTargets) == 0 {
		cancel()
		if src.tempFile != "" {
			_ = os.Remove(src.tempFile)
		}
		lines := []string{"Tidak ada nomor terdaftar di WhatsApp untuk dipanggil."}
		if len(nonWAList) > 0 {
			lines = append(lines, "", "*Bukan No WA (tidak masuk target caller):*")
			for i, n := range nonWAList {
				lines = append(lines, fmt.Sprintf("%d. +%s — bukan no WA", i+1, n))
			}
		}
		b.reply(chat, strings.Join(lines, "\n"))
		return
	}

	mediaLabel := "Tanpa media (cek status)"
	if hasMedia {
		mediaLabel = src.label
	}

	streamInfo := fmt.Sprintf("Audio: %s", audioPreset)
	if mode == modeVideo {
		streamInfo = fmt.Sprintf("Audio: %s | FPS: %d", audioPreset, videoFPS)
	}

	render := func(header string, results []multiCallResult, current string) string {
		answeredCount := 0
		unansweredCount := 0
		for _, r := range results {
			if r.AnswerIn != "" {
				answeredCount++
			} else {
				unansweredCount++
			}
		}

		lines := []string{
			fmt.Sprintf("*Multi-Call (%s)* — %d target WA aktif", mode.label(), len(regTargets)),
			fmt.Sprintf("Media: %s", mediaLabel),
			fmt.Sprintf("Mode Stream: %s", streamInfo),
			fmt.Sprintf("Timeout Memanggil: %s | Maks Tunggu: %s | Jeda: %s", callingTimeout, ringTimeout, multiCallDelay),
			"",
		}
		if len(nonWAList) > 0 {
			lines = append(lines, fmt.Sprintf("*Bukan No WA (%d — dilewati dari caller):*", len(nonWAList)))
			for _, n := range nonWAList {
				lines = append(lines, fmt.Sprintf("• +%s (bukan no WA)", n))
			}
			lines = append(lines, "")
		}
		if header != "" {
			lines = append(lines, header, "")
		}
		for i, r := range results {
			detail := r.Status
			if r.AnswerIn != "" {
				detail = fmt.Sprintf("Diangkat (angkat %s, durasi %s)", r.AnswerIn, r.CallDur)
			} else if r.RingAfter != "" {
				detail += fmt.Sprintf(" (menunggu %s)", r.RingAfter)
			}
			lines = append(lines, fmt.Sprintf("%d. +%s — %s", i+1, r.Number, detail))
		}
		if len(results) > 0 {
			lines = append(lines, "", fmt.Sprintf("Ringkasan Caller: *%d diangkat* • *%d tidak diangkat* • *%d bukan no WA*", answeredCount, unansweredCount, len(nonWAList)))
		}
		if current != "" {
			lines = append(lines, "", current)
		}
		return strings.Join(lines, "\n")
	}

	statusID := b.replyWithID(chat, render("Memulai antrian...", nil, fmt.Sprintf("Ketik *%sstopmulti* untuk membatalkan.", prefix)))

	go func() {
		defer func() {
			if src.tempFile != "" {
				_ = os.Remove(src.tempFile)
			}
			b.multiMu.Lock()
			b.multiCancel = nil
			b.multiMu.Unlock()
		}()

		var results []multiCallResult
		for i, num := range regTargets {
			if ctx.Err() != nil {
				break
			}
			idxLabel := fmt.Sprintf("[%d/%d]", i+1, len(regTargets))
			onUpdate := func(stateText string) {
				b.editMsg(chat, statusID, render(fmt.Sprintf("%s *+%s*: %s", idxLabel, num, stateText), results, fmt.Sprintf("Ketik *%sstopmulti* untuk membatalkan.", prefix)))
			}
			onUpdate("Memanggil...")
			res := b.runSingleQueueCall(ctx, chat, num, mode, src, hasMedia, onUpdate)
			results = append(results, res)

			if ctx.Err() != nil {
				break
			}
			if i < len(regTargets)-1 {
				b.editMsg(chat, statusID, render(fmt.Sprintf("Jeda anti-spam %s sebelum panggilan berikutnya...", multiCallDelay), results, fmt.Sprintf("Ketik *%sstopmulti* untuk membatalkan.", prefix)))
				t := time.NewTimer(multiCallDelay)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
				}
			}
		}

		finalHeader := "Antrian selesai."
		if ctx.Err() != nil {
			finalHeader = "Antrian dihentikan."
		}
		b.editMsg(chat, statusID, render(finalHeader, results, ""))
	}()
}

func (b *Bot) runSingleQueueCall(parentCtx context.Context, notifyChat types.JID, targetNum string, mode callMode, src mediaSource, hasMedia bool, onUpdate func(string)) multiCallResult {
	res := multiCallResult{Number: targetNum, Status: "Tidak diangkat"}
	start := time.Now()

	callCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	call, err := b.caller.CallWithOptions(callCtx, "+"+targetNum, meowcaller.CallOptions{
		Video: mode == modeVideo,
	})
	if err != nil {
		res.Status = "Tidak diangkat (error: " + err.Error() + ")"
		onUpdate("Gagal dipanggil: " + err.Error())
		return res
	}

	b.callMu.Lock()
	b.nextID++
	label := "Multi-Call"
	if hasMedia {
		label = src.label
	}
	sess := &activeSession{
		id:        b.nextID,
		mode:      mode,
		target:    targetNum,
		label:     label,
		startedAt: start,
		call:      call,
		cancel:    cancel,
		readyCh:   make(chan struct{}),
	}
	b.active = sess
	b.callMu.Unlock()

	ringCh := make(chan struct{}, 1)
	endCh := make(chan string, 1)
	var answeredAt time.Time
	var mu sync.Mutex
	isRinging := false
	isAnswered := false

	call.OnReady(func() {
		sess.once.Do(func() {
			close(sess.readyCh)
			mu.Lock()
			isAnswered = true
			answeredAt = time.Now()
			res.AnswerIn = fmt.Sprintf("%.1fs", answeredAt.Sub(start).Seconds())
			res.Status = "Diangkat"
			ansSnap := res.AnswerIn
			mu.Unlock()
			select {
			case ringCh <- struct{}{}:
			default:
			}
			if hasMedia {
				onUpdate(fmt.Sprintf("*Diangkat* dalam *%s* — memutar *%s*...", ansSnap, src.label))
				if mode == modeVideo {
					_ = call.SetVideoOrientation(0)
					go b.runVideoStream(callCtx, sess, notifyChat, src.urls)
				} else {
					go b.runAudioStream(callCtx, sess, notifyChat, src.urls)
				}
			} else {
				onUpdate(fmt.Sprintf("*Diangkat* dalam *%s* — menunggu selesai...", ansSnap))
			}
		})
	})

	call.OnEnd(func(reason string) {
		select {
		case endCh <- reason:
		default:
		}
	})

	callTimer := time.NewTimer(callingTimeout)
	defer callTimer.Stop()

	maxWaitTimer := time.NewTimer(ringTimeout)
	defer maxWaitTimer.Stop()

	for {
		select {
		case <-ringCh:
			if !callTimer.Stop() {
				select {
				case <-callTimer.C:
				default:
				}
			}
		case <-callTimer.C:
			mu.Lock()
			stillPreAnswer := !isRinging && !isAnswered
			if stillPreAnswer {
				isRinging = true
				res.RingAfter = fmt.Sprintf("%.1fs", time.Since(start).Seconds())
				res.Status = "Tidak diangkat / menunggu"
				ringSnap := res.RingAfter
				mu.Unlock()
				onUpdate(fmt.Sprintf("*Menunggu jawaban* (%s) — maks tunggu %s...", ringSnap, ringTimeout))
			} else {
				mu.Unlock()
			}
		case <-maxWaitTimer.C:
			mu.Lock()
			if !isAnswered {
				res.Status = fmt.Sprintf("Tidak diangkat (timeout %s)", ringTimeout)
				mu.Unlock()
				b.cleanupSession(sess.id, true)
				return res
			}
			mu.Unlock()
		case reason := <-endCh:
			mu.Lock()
			if isAnswered {
				res.CallDur = fmt.Sprintf("%.1fs", time.Since(answeredAt).Seconds())
				res.Status = "Diangkat"
			} else {
				res.Status = "Tidak diangkat (" + firstNonEmpty(reason, "ditolak/mati") + ")"
			}
			mu.Unlock()
			b.cleanupSession(sess.id, false)
			return res
		case <-parentCtx.Done():
			mu.Lock()
			if isAnswered {
				res.CallDur = fmt.Sprintf("%.1fs", time.Since(answeredAt).Seconds())
				res.Status = "Diangkat (dihentikan)"
			} else {
				res.Status = "Tidak diangkat (dibatalkan)"
			}
			mu.Unlock()
			b.cleanupSession(sess.id, true)
			return res
		}
	}
}