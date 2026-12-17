package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	// neturl "net/url"
	"os"
	"os/exec"
	ossignal "os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v3"
	"gopkg.in/yaml.v3"
	"periph.io/x/conn/v3/i2c"
	"periph.io/x/conn/v3/i2c/i2creg"
	"periph.io/x/host/v3"

	"nd-v26bx/boundedlog"
	"nd-v26bx/signal"
)

const (
	ConfigPath  = "/usr/local/bin/conf.yaml"
	IMEIPath    = "/etc/modem_imei"
	CHIPPath    = "/etc/chipid"
	ledBlueGPIO = "224"
	extGPIO1Pin = "139"
	extGPIO2Pin = "11"
	extGPIO3Pin = "64"
)

type conf struct {
	SN       string `yaml:"sn"`
	Com      string `yaml:"dev"`
	BaudRate int    `yaml:"baudrate"`
	VidSrc   string `yaml:"vidSrc"`
	SURL     string `yaml:"rtcssURL"`
	SignalingKey string `yaml:"signalingKey"`
	RtspURL  string `yaml:"rtspURL"`
}

var verbose *bool
var hasmodule bool
var cf conf

var i2cBus i2c.BusCloser
var oled *OLED128x32

// appModeLabel is the mode name shown on the OLED second row.
// ND-26 SMB: the only mode is SMB (video / Mode A is gone).
var appModeLabel = "SMB"
var webRTCDataActivity atomic.Bool

var disconnectHandled bool
var reconnecting bool
var reconnectMu sync.Mutex

// Serialize OLED writes from connection callbacks and the periodic refresh.
var oledDisplayMu sync.Mutex
var oledRows [4]string
var oledRowsValid bool
var oledDataUntil time.Time

// oledIDHoldUntil：开机 chipid 整屏页的保持窗口，期间不让连接状态页覆盖它。
var oledIDHoldUntil time.Time

var wlanSignalLevel atomic.Int32

func oledText(s string) string {
	// The 128-pixel row holds 16 ASCII glyphs at x=0 (8 pixels each).
	var out []byte
	for _, ch := range s {
		if ch < 32 || ch > 126 {
			ch = '?'
		}
		out = append(out, byte(ch))
		if len(out) == 16 {
			break
		}
	}
	return string(out)
}

func showOLEDConnections() {
	oledDisplayMu.Lock()
	defer oledDisplayMu.Unlock()
	if oled == nil {
		return
	}
	now := time.Now()
	if now.Before(oledIDHoldUntil) {
		return
	}

	iface, ip := getSSHLocalIP()
	label := "OFFLINE"
	if iface == "eth0" {
		label = "LAN"
	} else if iface == "wlan0" {
		label = "WLAN"
		if level := wlanSignalLevel.Load(); level != 0 {
			label = fmt.Sprintf("WLAN LV%d", level)
		}
	}
	network := label
	if ip != "" {
		network += " " + ip
	}
	// A full IPv4 plus WLAN can exceed 16 glyphs. Rotate the first row between
	// interface and complete IP in that case; never truncate an address.
	if len(network) > 16 {
		if now.Unix()/2%2 == 0 {
			network = label
		} else {
			network = ip
		}
	}
	// 断网就写 OFFLINE：有 IP 但信令和通话都断了，说明网不通。
	// Wi-Fi 断了但 IP 还在时也会这样。不新开线程，就在原来每 2 秒的刷新里判断。
	if iface != "" && !mqttSignalOnline.Load() && !mqttAppConnected.Load() {
		network = "OFFLINE"
	}
	signaling, mqttStatus, rtcStatus := "", "", ""
	modeRow := appModeLabel
	if mqttSignalOnline.Load() {
		signaling = "SIGNALING"
	}
	if signaling != "" {
		modeRow = appModeLabel + " " + signaling
	}
	if channel := mqttActive.Load(); channel != nil && channel.Connected() {
		mqttStatus = "MQTT"
	}
	if mqttAppConnected.Load() {
		rtcStatus = "WEBRTC"
		if webRTCDataActivity.Swap(false) {
			oledDataUntil = now.Add(4 * time.Second)
		}
		if now.Before(oledDataUntil) {
			rtcStatus += " DATA"
		}
	} else {
		oledDataUntil = time.Time{}
	}
	writeOLEDRowsLocked([4]string{network, modeRow, mqttStatus, rtcStatus})
}

func writeOLEDRowsLocked(rows [4]string) {
	for row, text := range rows {
		if !oledRowsValid || text != oledRows[row] {
			oled.ShowString(row, 0, fmt.Sprintf("%-16s", oledText(text)))
		}
	}
	oledRows, oledRowsValid = rows, true
}

// Existing status callbacks request a refresh of the connection screen.
func showOLEDLines(_, _, _, _ string) {
	showOLEDConnections()
}

func startOLEDConnectionRefresh() {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		refreshWLANSignal()
		for range ticker.C {
			refreshWLANSignal()
		}
	}()
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			showOLEDConnections()
		}
	}()
}

func refreshWLANSignal() {
	if iface, _ := getSSHLocalIP(); iface != "wlan0" {
		wlanSignalLevel.Store(0)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/usr/sbin/iw", "dev", "wlan0", "link").Output()
	if err == nil {
		for _, line := range strings.Split(string(output), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[0] == "signal:" && fields[2] == "dBm" {
				signal, err := strconv.Atoi(fields[1])
				if err == nil && signal >= -127 && signal < 0 {
					// Each 5 dB step from -90 to -45 maps to a level from 1 to 10.
					level := max(1, min(10, 1+(signal+90)/5))
					wlanSignalLevel.Store(int32(level))
					return
				}
			}
		}
	}
	wlanSignalLevel.Store(0)
}

func showOLEDStatus(step, status string) {
	showOLEDLines("NANODO", step, status, "")
}

func getPublicIPOnce() (string, error) {
	client := http.Client{Timeout: 3 * time.Second}
	urls := []string{
		"http://api.ipify.org",
		"http://ifconfig.me/ip",
	}
	for _, u := range urls {
		resp, err := client.Get(u)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		ip := strings.TrimSpace(string(body))
		if net.ParseIP(ip) != nil {
			return ip, nil
		}
	}
	return "", fmt.Errorf("failed to get public ip")
}

func waitPublicIP() string {
	for i := 0; i < 10; i++ {
		ip, err := getPublicIPOnce()
		if err == nil && ip != "" {
			return ip
		}
		log.Printf("NET: waiting public ip, retry=%d err=%v", i+1, err)
		showOLEDLines("NANODO", "GET PUBLIC IP", fmt.Sprintf("TRY %d", i+1), "")
		time.Sleep(2 * time.Second)
	}
	return "UNKNOWN"
}

// defaultRouteIface returns the interface carrying the default route
// (destination 00000000 in /proc/net/route) with the lowest metric,
// or "" when there is no default route.
func defaultRouteIface() string {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	best := ""
	bestMetric := 0
	for i, line := range strings.Split(string(data), "\n") {
		if i == 0 || line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" {
			continue
		}
		m, err := strconv.Atoi(f[6])
		if err != nil {
			continue
		}
		if best == "" || m < bestMetric {
			best, bestMetric = f[0], m
		}
	}
	return best
}

// ipv4OfIface returns the first usable IPv4 address of the named
// interface, skipping loopback and link-local addresses.
func ipv4OfIface(name string) (string, bool) {
	iface, err := net.InterfaceByName(name)
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return "", false
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", false
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP.To4()
		if ip == nil || ip[0] == 127 || ip[0] == 169 {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// getSSHLocalIP returns the IPv4 address used for local SSH access.
// It follows the interface carrying the default route, so a stale eth0
// address left behind after the cable is unplugged no longer wins over
// the live wlan0 address. Without a default route it falls back to the
// previous eth0-then-wlan0 preference.
func getSSHLocalIP() (string, string) {
	if name := defaultRouteIface(); name != "" {
		if ip, ok := ipv4OfIface(name); ok {
			return name, ip
		}
	}
	for _, name := range []string{"eth0", "wlan0"} {
		if ip, ok := ipv4OfIface(name); ok {
			return name, ip
		}
	}
	return "", ""
}

func sendWebRTCData(dc *webrtc.DataChannel, data []byte) error {
	if err := dc.Send(data); err != nil {
		return err
	}
	if len(data) > 0 {
		webRTCDataActivity.Store(true)
	}
	return nil
}

func sendJSONToPC(dc *webrtc.DataChannel, obj interface{}) {
	if dc == nil {
		return
	}
	data, err := json.Marshal(obj)
	if err != nil {
		log.Println("JSON: marshal failed:", err)
		return
	}
	if err := sendWebRTCData(dc, data); err != nil {
		log.Println("JSON: send failed:", err)
	}
}

// handleDCMessage routes WebRTC data-channel messages.
// ND-26 SMB only speaks JSON commands (pc_smb_*, file_download_*).
// Binary rover/PTZ/OTA frames are not handled here.
func handleDCMessage(data []byte, dc *webrtc.DataChannel) {
	if len(data) == 0 || data[0] != '{' {
		return
	}
	webRTCDataActivity.Store(true)
	var message map[string]interface{}
	if err := json.Unmarshal(data, &message); err != nil {
		log.Printf("Invalid raw JSON message: %v", err)
		return
	}
	handleJSONCommand(message, dc)
}

func handleJSONCommand(message map[string]interface{}, dc *webrtc.DataChannel) bool {
	cmd, _ := message["cmd"].(string)
	if cmd == "" {
		cmd, _ = message["type"].(string)
	}
	switch cmd {
	case "pc_smb_connect", "pc_smb_disconnect", "pc_smb_list", "pc_smb_download":
		handlePCSMBCommand(message, dc)
		return true
	case "download_file":
		startNanodoFileDownload(message, dc)
		return true
	case "file_download_ready", "file_download_ack", "file_download_complete", "file_download_cancel":
		handleNanodoFileDownloadControl(message)
		return true
	}
	return false
}

func init() {
	log.Println("NanoDo firmware starting")

	verbose = flag.Bool("verbose", false, "enable runtime log")
	flag.BoolVar(&hasmodule, "module", true, "report 4G module status")
	flag.BoolVar(&hasmodule, "m", true, "report 4G module status (shorthand)")
	flag.Parse()

	data, err := os.ReadFile(ConfigPath)
	if err != nil {
		log.Fatalf("Read yaml File err: %v ", err)
	}

	err = yaml.Unmarshal(data, &cf)
	if err != nil {
		log.Fatalf("Unmarshal err: %v", err)
	}
	log.Printf("conf: SN=%s VidSrc=%s SURL=%s signalingKey=%s", cf.SN, cf.VidSrc, cf.SURL, map[bool]string{true: "set", false: "MISSING"}[cf.SignalingKey != ""])

	if cf.SURL == "" || cf.VidSrc == "" {
		log.Fatalf("Please check conf.yaml, exit.")
	}

	if cf.VidSrc == "mipi" {
		// MIPI is intentionally NOT started here.
		// The WebApp sends start_mipi when the user selects MIPI Camera.
		log.Println("Current video source is mipi. Manual WebApp start is enabled.")
		cf.RtspURL = "rtsp://127.0.0.1/live"
	}

	chipid, err := os.ReadFile(CHIPPath)
	if err != nil {
		log.Printf("Read modem imei err %v \n", err)
	}
	idStr := strings.TrimSpace(string(chipid))
	if idStr != "" {
		cf.SN = idStr
		log.Println("CHIP SN: " + cf.SN)
	}
}

// ========================================================== 网络时间同步 ============================================
func startNetworkTimeSync() {
	go func() {
		servers := []string{"pool.ntp.org", "time.google.com", "time.cloudflare.com"}
		for {
			for _, server := range servers {
				log.Printf("TIME: syncing system time from %s ...", server)
				cmd := exec.Command("ntpclient", "-s", "-h", server)
				output, err := cmd.CombinedOutput()
				if err == nil {
					log.Printf("TIME: system time synchronized successfully: %s",
						time.Now().Format("2006-01-02 15:04:05 MST"))
					if len(output) > 0 {
						log.Printf("TIME: ntpclient: %s", strings.TrimSpace(string(output)))
					}
					return
				}
				if len(output) > 0 {
					log.Printf("TIME: sync failed from %s: %v, output=%s",
						server, err, strings.TrimSpace(string(output)))
				} else {
					log.Printf("TIME: sync failed from %s: %v", server, err)
				}
				time.Sleep(2 * time.Second)
			}
			log.Println("TIME: network/NTP not ready, retry in 10 seconds")
			time.Sleep(10 * time.Second)
		}
	}()
}

// waitForNetwork 等 eth0/wlan0 拿到 IPv4。S20 早拉起时 WiFi 要 40 秒左右才关联，
// 信令拨号必须等它，否则会直接落到离线模式。用单调时钟计时，NTP 校时跳变不影响超时。
func waitForNetwork(timeout time.Duration) bool {
	start := time.Now()
	for {
		if iface, ip := getSSHLocalIP(); ip != "" {
			log.Printf("NET: 网络就绪 %s=%s（等待 %.1f 秒）", iface, ip, time.Since(start).Seconds())
			return true
		}
		if time.Since(start) >= timeout {
			log.Printf("NET: 等待网络超时 %.0f 秒，按离线模式继续", timeout.Seconds())
			return false
		}
		time.Sleep(1 * time.Second)
	}
}

// mqttConfigPath 与 mqtt_channel.go 里的取法保持一致，用来判断 MQTT 是否启用。
func mqttConfigPath() string {
	if p := os.Getenv("NANODO_MQTT_CONFIG"); p != "" {
		return p
	}
	return "/usr/local/bin/mqtt.json"
}

// waitMQTTConnected 等 MQTT 真正连上，最多 timeout；超时不算失败，后台还会自己重连。
func waitMQTTConnected(timeout time.Duration) bool {
	start := time.Now()
	for {
		if ch := mqttActive.Load(); ch != nil && ch.Connected() {
			log.Printf("BOOT: 阶段2 MQTT 已连接（%.1f 秒）", time.Since(start).Seconds())
			return true
		}
		if time.Since(start) >= timeout {
			log.Printf("BOOT: 阶段2 等待 MQTT 超时 %.0f 秒，继续启动（后台自动重连）", timeout.Seconds())
			return false
		}
		time.Sleep(1 * time.Second)
	}
}

func main() {

	// ===== 日志初始化（必须在最前）=====
	log.SetOutput(boundedlog.New("nanodo.log"))

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// ===== 日志初始化结束 =====

	// ===== 调试/演示用：<程序> bootanim 只重播一遍开机动画后退出，不启动常驻功能 =====
	if len(os.Args) > 1 && os.Args[1] == "bootanim" {
		playBootAnimationOnce()
		return
	}

	// ===== 开机动画：程序启动第一时间点亮 OLED，播 5 秒 nanodo 形象动画 =====
	playBootAnimationOnce()

	// ===== 动画之后整屏显示 chipid（ID=值），让用户直接看到这台设备的编号 =====
	playChipIDPageOnce()

	// ===== 分阶段启动（顺序固定，不要打乱）：① 确认联网 → ② MQTT → ③ 信令 =====
	// 程序被 S20 提前到开机 6.8 秒拉起，而 WiFi 要 40 秒左右才关联，
	// 所以后面所有联网动作都必须排在这一步之后，否则会一开机就落到离线模式。
	showOLEDLines("NANODO", "STEP1 NETWORK", "WAIT FOR WIFI", "")
	if waitForNetwork(45 * time.Second) {
		log.Println("BOOT: 阶段1 网络已就绪")
	} else {
		log.Println("BOOT: 阶段1 网络未就绪，先继续（MQTT/信令都会自己重试）")
	}

	// 网络通了才校准时间（NTP 也要网络）
	startNetworkTimeSync()

	// 阶段2：MQTT（内部自带 5s/30s 重连）；只有配置存在时才等它连上
	showOLEDLines("NANODO", "STEP2 MQTT", "CONNECTING", "")
	startMQTTChannel(cf.SN)
	if _, e := os.Stat(mqttConfigPath()); e == nil {
		waitMQTTConnected(20 * time.Second)
	} else {
		log.Println("BOOT: 阶段2 跳过（没有 mqtt.json）")
	}

	//初始化扩展GPIO
	if _, err := host.Init(); err != nil {
		log.Println("Failed to init host drivers!!")
	}

	//============================================初始化 I2C， mcp oled
	// 初始化 I2C 总线（修复多返回值问题）
	i2cBus, err := i2creg.Open("/dev/i2c-2")
	if err != nil {
		log.Fatalf("Failed to open I2C bus: %v", err)
	}
	defer i2cBus.Close()

	log.Printf("main程序------------第4步：初始化I2C成功 ")

	//128x32的OLED初始化
	//oled := NewOLED128x32(i2cBus, 0x3C) // 需确保NewOLED128x32函数适配128x32
	oled = NewOLED128x32(i2cBus, 0x3C) // apr 11
	oledInitErr := initI2CDeviceWithTimeout("OLED128x32", func() error {
		return oled.Init()
	})
	if oledInitErr != nil {
		// 1. 拼接标准化错误提示（完全匹配需求文案）
		errMsg := fmt.Sprintf("OLED128x32没有接好，错误：%v，请接好后重新启动SOC", oledInitErr)
		// 2. 输出到控制台（简洁无格式，避免日志流干扰）
		log.Println(errMsg)
		// 3. 写入日志文件（留痕便于排查）

		// 4. 强制终止程序（优先级最高，确保不会继续运行）
		os.Exit(1)
	}

	log.Printf("main程序------------第8步：OLED 初始化成功 ")
	showOLEDStatus("OLED INIT", "OK")
	startOLEDConnectionRefresh()
	time.Sleep(1 * time.Second)

	// Skip public IP query to avoid long boot delay.
	// If signal server connects, network is already OK for nanodo.
	log.Println("NET: Skip public IP query. Start RTC directly.")
	showOLEDLines("NETWORK", "SKIP PUBLIC IP", "NEXT: RTC", "")
	time.Sleep(1 * time.Second)
	showOLEDStatus("INIT", "SMB")

	//开启RTC信令（仅数据通道，无视频）
	showOLEDStatus("RTC", "PREPARE")
	signalingURL := cf.SURL
	roomID := cf.SN + ".rtc"
	//idStr := "18561c0f01967"
	//roomID := idStr + ".rtc"
	opts := signal.DefaultOptions()
	opts.SignalingKey = cf.SignalingKey
	if opts.SignalingKey == "" {
		log.Fatalf("conf.yaml missing signalingKey, exit.")
	}

	conn := signal.NewConnection(signalingURL, roomID, opts, *verbose, false)
	//defer conn.Disconnect()  427 改 没联网时， 就不会程序死了

	var dc *webrtc.DataChannel
	conn.OnOpen(func(metadata *interface{}) {
		mqttSignalOnline.Store(true)

		log.Printf("RTC: Connecting")
		showOLEDLines("NANODO", "SIGNAL ONLINE", "PREPARE DATA CH", "")

		dc, err = conn.CreateDataChannel("DC4WX", nil)
		if err != nil {
			log.Println("RTC: no up computer yet.")
			showOLEDLines("NANODO", "SIGNAL ONLINE", "WAIT APP", "")
			return
		}
		log.Printf("RTC: CreateDataChannel: label=%s, id=%d", dc.Label(), dc.ID())
		showOLEDLines("NANODO", "SIGNAL ONLINE", "WAIT APP", "")

		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			//log.Printf("RTC: Message from DataChannel '%s': % X", dc.Label(), msg.Data)
			handleDCMessage(msg.Data, dc)
		})
		dc.OnOpen(func() { log.Println("RTC: DataChannel open") })
	})

	conn.OnDataChannel(func(d *webrtc.DataChannel) {

		log.Printf("RTC: New DataChannel label=%s, id=%d", d.Label(), d.ID())
		showOLEDLines("PC CONNECT", "DATA CH", d.Label(), "WAIT CMD")

		d.OnOpen(func() {
			log.Printf("RTC: DataChannel open label=%s", d.Label())
			showOLEDLines("PC CONNECT", "DATA CH OPEN", "WAIT CMD", "")
		})

		d.OnMessage(func(msg webrtc.DataChannelMessage) {
			//log.Printf("RTC: Message from DataChannel '%s': % X", d.Label(), msg.Data)
			handleDCMessage(msg.Data, d)
		})
	})

	conn.OnConnect(func(_, _ *webrtc.TrackLocalStaticSample) {
		mqttAppConnected.Store(true)
		// 新增：允许下一次断开处理
		disconnectHandled = false
		reconnecting = false

		log.Println("RTC: ICE is connected.")
		showOLEDLines("NANODO", "APP CONNECTED", "WAIT CMD", "")

	})

	conn.OnDisconnect(func(reason string, err error) {
		mqttSignalOnline.Store(false)
		mqttAppConnected.Store(false)
		webRTCDataActivity.Store(false)
		if disconnectHandled {
			log.Println("RTC: OnDisconnect ignored, already handled.")
			return
		}
		disconnectHandled = true

		dc = nil
		closePCSMBOnWebRTCDisconnect()

		if oled != nil {
			showOLEDLines("RTC DISCONNECT", reason, "WAIT RECONNECT", "")
		}

		log.Println("RTC: ICE is disconnected, keep program running and reconnect signal.")
		reconnectSignal(conn)

		return
	})

	conn.OnBye(func() {
		mqttAppConnected.Store(false)
		webRTCDataActivity.Store(false)
		closePCSMBOnWebRTCDisconnect()
		if disconnectHandled {
			log.Println("RTC: OnBye ignored, already handled.")
			return
		}
		disconnectHandled = true

		dc = nil

		if oled != nil {
			showOLEDLines("WEBAPP BYE", "WAIT RECONNECT", "", "")
		}

		log.Println("RTC: Remote peer left, keep program running and reconnect signal.")
		reconnectSignal(conn)

		return
	})

	// 开机被 S20 提前拉起时，WiFi 往往还没关联（实测 40 秒左右才拿到 IP）。
	// 这里先等网络就绪再拨信令，否则一拨就 "network is unreachable"，整机停在离线模式。
	showOLEDLines("NANODO", "CHECK NETWORK", "WAIT FOR WIFI", "")
	waitForNetwork(45 * time.Second)
	showOLEDLines("NANODO", "SIGNAL CONNECT", "PLEASE WAIT", "")
	err = conn.Connect()
	for attempt := 1; err != nil && attempt <= 2; attempt++ {
		log.Printf("RTC: 信令连接失败，%d 秒后重试（第 %d 次）: %v", 8*attempt, attempt, err)
		time.Sleep(time.Duration(8*attempt) * time.Second)
		err = conn.Connect()
	}
	if err != nil {
		log.Println("RTC: Failed to connect signal server, offline mode, err:", err)
		// 开机就连不上也一样：后台一直重试，不再停在离线模式。
		reconnectSignal(conn)

		if oled != nil {
			showOLEDLines("NANODO", "SIGNAL OFFLINE", "CHECK NETWORK", "")
			time.Sleep(5 * time.Second)
		}
	} else {
		log.Printf("RTC: log to /usr/local/bin  Successfully connected to signal server at %s with room ID %s\n", signalingURL, roomID)
	}

	log.Println("MAIN: post-connect, start background goroutines")

	// Connection callbacks retain ownership of the status rows.

	// ready.wav 已在开机动画那一步同时播出，这里不再重复播，也不再空等 5 秒

	// Boot is complete. Show the local DHCP address so a user can SSH into NanoDo.
	// Prefer eth0; if Ethernet is unavailable, use wlan0.
	if iface, ip := getSSHLocalIP(); ip != "" {
		log.Printf("SSH: %s IP = %s", iface, ip)
		// The fourth row already shows this IP on every page.
	} else {
		log.Println("SSH: no local IPv4 address found on eth0/wlan0")
		showOLEDLines("NANODO", "NO NETWORK", "CHECK WIFI", "")
	}

	log.Println("MAIN: pre-waitInterrupt")
	waitInterrupt()

} // main

// 设置舵机角度

/*func submitToServer(data map[string]string) error {
	const serverURL = "https://www.wirelessx.io/api.php" // 替换为实际的服务器 URL

	// 将数据编码为 application/x-www-form-urlencoded 格式
	formData := neturl.Values{}
	for key, value := range data {
		formData.Set(key, value)
	}

	// 发送 HTTP POST 请求
	resp, err := http.PostForm(serverURL, formData)
	if err != nil {
		return fmt.Errorf("failed to send request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected server response: %s", resp.Status)
	}

	log.Println("Log uploaded to SaaS server successfully.")
	return nil
}
*/
/*func uploadLogToServer(chipID, netStatus, gpsInfo string) error {
	// 准备要上传的数据
	data := map[string]string{
		"act":             "puffin_access_log",
		"operate":         "connected", // 此处为连接状态
		"puffin_id":       chipID,
		"connection_time": fmt.Sprintf("%d", time.Now().Unix()), // 使用 Unix 时间戳
		"disconnect_time": "",                                   // 空字符串
		"fourg_params":    netStatus,                            // 格式化 4G 参数为 JSON
		"gps_params":      gpsInfo,                              // 空 JSON 对象
		"source":          "soc",
	}

	// 提交日志到服务器
 //	return submitToServer(data)
}
*/

func waitInterrupt() {
	var endWaiter sync.WaitGroup
	endWaiter.Add(1)
	interruptChannel := make(chan os.Signal, 1)
	ossignal.Notify(interruptChannel, os.Interrupt)
	go func() {
		<-interruptChannel
		log.Printf("Interrupt")
		endWaiter.Done()
	}()
	endWaiter.Wait()
}

// 完整字库 apr09
var font8x8 = map[byte][8]byte{
	' ': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	'0': {0x00, 0x3C, 0x46, 0x4A, 0x52, 0x62, 0x3C, 0x00},
	'1': {0x00, 0x00, 0x42, 0x7E, 0x40, 0x00, 0x00, 0x00},
	'2': {0x00, 0x62, 0x52, 0x52, 0x52, 0x4E, 0x00, 0x00},
	'3': {0x00, 0x22, 0x42, 0x4A, 0x4A, 0x36, 0x00, 0x00},
	'4': {0x00, 0x10, 0x18, 0x14, 0x12, 0x7E, 0x10, 0x00},
	'5': {0x00, 0x2E, 0x4A, 0x4A, 0x4A, 0x32, 0x00, 0x00},
	'6': {0x00, 0x3C, 0x4A, 0x4A, 0x4A, 0x30, 0x00, 0x00},
	'7': {0x00, 0x02, 0x62, 0x12, 0x0A, 0x06, 0x00, 0x00},
	'8': {0x00, 0x34, 0x4A, 0x4A, 0x4A, 0x34, 0x00, 0x00},
	'9': {0x00, 0x0C, 0x52, 0x52, 0x52, 0x3C, 0x00, 0x00},
	'A': {0x00, 0x7C, 0x12, 0x12, 0x12, 0x7C, 0x00, 0x00},
	'B': {0x00, 0x7E, 0x4A, 0x4A, 0x4A, 0x34, 0x00, 0x00},
	'C': {0x00, 0x3C, 0x42, 0x42, 0x42, 0x24, 0x00, 0x00},
	'D': {0x00, 0x7E, 0x42, 0x42, 0x24, 0x18, 0x00, 0x00},
	'E': {0x00, 0x7E, 0x4A, 0x4A, 0x4A, 0x42, 0x00, 0x00},
	'F': {0x00, 0x7E, 0x0A, 0x0A, 0x0A, 0x02, 0x00, 0x00},
	'G': {0x00, 0x3C, 0x42, 0x4A, 0x4A, 0x3A, 0x00, 0x00},
	'H': {0x00, 0x7E, 0x08, 0x08, 0x08, 0x7E, 0x00, 0x00},
	'I': {0x00, 0x00, 0x42, 0x7E, 0x42, 0x00, 0x00, 0x00},
	'J': {0x00, 0x20, 0x40, 0x42, 0x3E, 0x02, 0x00, 0x00},
	'K': {0x00, 0x7E, 0x08, 0x14, 0x22, 0x40, 0x00, 0x00},
	'L': {0x00, 0x7E, 0x40, 0x40, 0x40, 0x40, 0x00, 0x00},
	'M': {0x00, 0x7E, 0x04, 0x18, 0x04, 0x7E, 0x00, 0x00},
	'N': {0x00, 0x7E, 0x04, 0x08, 0x10, 0x7E, 0x00, 0x00},
	'O': {0x00, 0x3C, 0x42, 0x42, 0x42, 0x3C, 0x00, 0x00},
	'P': {0x00, 0x7E, 0x12, 0x12, 0x12, 0x0C, 0x00, 0x00},
	'Q': {0x00, 0x3C, 0x42, 0x52, 0x22, 0x5C, 0x00, 0x00},
	'R': {0x00, 0x7E, 0x12, 0x12, 0x32, 0x4C, 0x00, 0x00},
	'S': {0x00, 0x24, 0x4A, 0x4A, 0x4A, 0x30, 0x00, 0x00},
	'T': {0x00, 0x02, 0x02, 0x7E, 0x02, 0x02, 0x00, 0x00},
	'U': {0x00, 0x3E, 0x40, 0x40, 0x40, 0x3E, 0x00, 0x00},
	'V': {0x00, 0x1E, 0x20, 0x40, 0x20, 0x1E, 0x00, 0x00},
	'W': {0x00, 0x7E, 0x20, 0x18, 0x20, 0x7E, 0x00, 0x00},
	'X': {0x00, 0x62, 0x14, 0x08, 0x14, 0x62, 0x00, 0x00},
	'Y': {0x00, 0x06, 0x08, 0x70, 0x08, 0x06, 0x00, 0x00},
	'Z': {0x00, 0x62, 0x52, 0x4A, 0x46, 0x42, 0x00, 0x00},
	'a': {0x00, 0x20, 0x54, 0x54, 0x54, 0x78, 0x00, 0x00},
	'b': {0x00, 0x7E, 0x48, 0x48, 0x48, 0x30, 0x00, 0x00},
	'c': {0x00, 0x38, 0x44, 0x44, 0x44, 0x20, 0x00, 0x00},
	'd': {0x00, 0x30, 0x48, 0x48, 0x48, 0x7E, 0x00, 0x00},
	'e': {0x00, 0x38, 0x54, 0x54, 0x54, 0x18, 0x00, 0x00},
	'f': {0x00, 0x08, 0x7C, 0x0A, 0x02, 0x04, 0x00, 0x00},
	'g': {0x00, 0x18, 0xA4, 0xA4, 0xA4, 0x7C, 0x00, 0x00},
	'h': {0x00, 0x7E, 0x08, 0x08, 0x08, 0x70, 0x00, 0x00},
	'i': {0x00, 0x00, 0x48, 0x7A, 0x40, 0x00, 0x00, 0x00},
	'j': {0x00, 0x40, 0x80, 0x80, 0x7A, 0x00, 0x00, 0x00},
	'k': {0x00, 0x7E, 0x10, 0x28, 0x44, 0x00, 0x00, 0x00},
	'l': {0x00, 0x00, 0x42, 0x7E, 0x40, 0x00, 0x00, 0x00},
	'm': {0x00, 0x7C, 0x04, 0x18, 0x04, 0x78, 0x00, 0x00},
	'n': {0x00, 0x7C, 0x08, 0x04, 0x04, 0x78, 0x00, 0x00},
	'o': {0x00, 0x38, 0x44, 0x44, 0x44, 0x38, 0x00, 0x00},
	'p': {0x00, 0xFC, 0x24, 0x24, 0x24, 0x18, 0x00, 0x00},
	'q': {0x00, 0x18, 0x24, 0x24, 0x24, 0xFC, 0x00, 0x00},
	'r': {0x00, 0x7C, 0x08, 0x04, 0x04, 0x08, 0x00, 0x00},
	's': {0x00, 0x48, 0x54, 0x54, 0x54, 0x20, 0x00, 0x00},
	't': {0x00, 0x04, 0x3E, 0x44, 0x40, 0x20, 0x00, 0x00},
	'u': {0x00, 0x3C, 0x40, 0x40, 0x20, 0x7C, 0x00, 0x00},
	'v': {0x00, 0x1C, 0x20, 0x40, 0x20, 0x1C, 0x00, 0x00},
	'w': {0x00, 0x3C, 0x40, 0x30, 0x40, 0x3C, 0x00, 0x00},
	'x': {0x00, 0x44, 0x28, 0x10, 0x28, 0x44, 0x00, 0x00},
	'y': {0x00, 0x1C, 0xA0, 0xA0, 0xA0, 0x7C, 0x00, 0x00},
	'z': {0x00, 0x44, 0x64, 0x54, 0x4C, 0x44, 0x00, 0x00},
	':': {0x00, 0x00, 0x36, 0x36, 0x00, 0x00, 0x00, 0x00},
	'.': {0x00, 0x00, 0x40, 0x60, 0x00, 0x00, 0x00, 0x00},
	'-': {0x00, 0x08, 0x08, 0x08, 0x08, 0x08, 0x00, 0x00},
	'_': {0x00, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00, 0x00},
	'/': {0x00, 0x60, 0x10, 0x08, 0x04, 0x02, 0x00, 0x00},
	'(': {0x00, 0x00, 0x1C, 0x22, 0x41, 0x00, 0x00, 0x00},
	')': {0x00, 0x00, 0x41, 0x22, 0x1C, 0x00, 0x00, 0x00},
	'%': {0x00, 0x62, 0x64, 0x08, 0x13, 0x23, 0x00, 0x00},
	'+': {0x00, 0x08, 0x08, 0x3E, 0x08, 0x08, 0x00, 0x00},
	'=': {0x00, 0x3E, 0x00, 0x00, 0x3E, 0x00, 0x00, 0x00},
}

type Font16x8 [16]byte

var font16x8 = map[byte]Font16x8{

	// ===== 空格 =====
	' ': {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},

	// ===== 数字 0~9 =====
	'0': {0xF0, 0xF8, 0x0C, 0x04, 0x04, 0x0C, 0xF8, 0xF0, 0x0F, 0x1F, 0x30, 0x20, 0x20, 0x30, 0x1F, 0x0F},
	'1': {0x00, 0x10, 0x18, 0xFC, 0xFC, 0x00, 0x00, 0x00, 0x00, 0x20, 0x20, 0x3F, 0x3F, 0x20, 0x20, 0x00},
	'2': {0x18, 0x1C, 0x04, 0x84, 0xC4, 0x7C, 0x38, 0x00, 0x30, 0x38, 0x2E, 0x27, 0x23, 0x21, 0x20, 0x00},
	'3': {0x18, 0x1C, 0x44, 0x44, 0x44, 0xFC, 0xB8, 0x00, 0x18, 0x38, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'4': {0x80, 0xE0, 0x70, 0x18, 0xFC, 0xFC, 0x00, 0x00, 0x07, 0x06, 0x06, 0x06, 0x3F, 0x3F, 0x06, 0x06},
	'5': {0xFC, 0xFC, 0x44, 0x44, 0x44, 0xC4, 0x84, 0x00, 0x18, 0x38, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'6': {0xF0, 0xF8, 0x4C, 0x44, 0x44, 0xCC, 0x88, 0x00, 0x0F, 0x1F, 0x22, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'7': {0x1C, 0x1C, 0x04, 0x84, 0xE4, 0x7C, 0x1C, 0x00, 0x00, 0x00, 0x3E, 0x3F, 0x01, 0x00, 0x00, 0x00},
	'8': {0xB8, 0xFC, 0x44, 0x44, 0x44, 0xFC, 0xB8, 0x00, 0x1F, 0x3F, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'9': {0x78, 0xFC, 0x84, 0x84, 0x84, 0xFC, 0xF8, 0x00, 0x00, 0x21, 0x33, 0x12, 0x1A, 0x0F, 0x07, 0x00},

	// ===== 大写 A~Z =====
	'A': {0x00, 0xC0, 0xF8, 0x3C, 0x3C, 0xF8, 0xC0, 0x00, 0x20, 0x3E, 0x07, 0x01, 0x01, 0x07, 0x3E, 0x20},
	'B': {0x04, 0xFC, 0xFC, 0x44, 0x44, 0xFC, 0xB8, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'C': {0xF0, 0xF8, 0x0C, 0x04, 0x04, 0x0C, 0x18, 0x00, 0x0F, 0x1F, 0x30, 0x20, 0x20, 0x30, 0x18, 0x00},
	'D': {0x04, 0xFC, 0xFC, 0x04, 0x0C, 0xF8, 0xF0, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x30, 0x1F, 0x0F, 0x00},
	'E': {0x04, 0xFC, 0xFC, 0x44, 0xE4, 0x04, 0x1C, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x23, 0x20, 0x38, 0x00},
	'F': {0x04, 0xFC, 0xFC, 0x44, 0xE4, 0x04, 0x1C, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x03, 0x00, 0x00, 0x00},
	'G': {0xF0, 0xF8, 0x0C, 0x44, 0x44, 0xCC, 0x88, 0x00, 0x0F, 0x1F, 0x30, 0x20, 0x23, 0x3F, 0x1F, 0x00},
	'H': {0xFC, 0xFC, 0x40, 0x40, 0x40, 0xFC, 0xFC, 0x00, 0x3F, 0x3F, 0x02, 0x02, 0x02, 0x3F, 0x3F, 0x00},
	'I': {0x00, 0x04, 0xFC, 0xFC, 0x04, 0x00, 0x00, 0x00, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x00, 0x00, 0x00},
	'J': {0x00, 0x80, 0x00, 0x04, 0xFC, 0xFC, 0x04, 0x00, 0x18, 0x30, 0x20, 0x20, 0x1F, 0x0F, 0x00, 0x00},
	'K': {0x04, 0xFC, 0xFC, 0x40, 0xE0, 0xBC, 0x1C, 0x00, 0x20, 0x3F, 0x3F, 0x02, 0x07, 0x3D, 0x38, 0x00},
	'L': {0x04, 0xFC, 0xFC, 0x00, 0x00, 0x00, 0x00, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x20, 0x20, 0x30, 0x00},
	'M': {0xFC, 0xFC, 0x38, 0xE0, 0x38, 0xFC, 0xFC, 0x00, 0x3F, 0x3F, 0x00, 0x03, 0x00, 0x3F, 0x3F, 0x00},
	'N': {0xFC, 0xFC, 0x38, 0xE0, 0x00, 0xFC, 0xFC, 0x00, 0x3F, 0x3F, 0x00, 0x03, 0x0E, 0x3F, 0x3F, 0x00},
	'O': {0xF0, 0xF8, 0x0C, 0x04, 0x0C, 0xF8, 0xF0, 0x00, 0x0F, 0x1F, 0x30, 0x20, 0x30, 0x1F, 0x0F, 0x00},
	'P': {0x04, 0xFC, 0xFC, 0x44, 0x44, 0x7C, 0x38, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x01, 0x01, 0x00, 0x00},
	'Q': {0xF0, 0xF8, 0x0C, 0x04, 0x0C, 0xF8, 0xF0, 0x00, 0x0F, 0x1F, 0x30, 0x38, 0x3C, 0x1F, 0x2F, 0x00},
	'R': {0x04, 0xFC, 0xFC, 0x44, 0xC4, 0x7C, 0x38, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x03, 0x3F, 0x3C, 0x00},
	'S': {0x38, 0x7C, 0x44, 0x44, 0x44, 0xC4, 0x80, 0x00, 0x18, 0x38, 0x20, 0x20, 0x23, 0x3F, 0x1F, 0x00},
	'T': {0x00, 0x04, 0xFC, 0xFC, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x3F, 0x3F, 0x00, 0x00, 0x00, 0x00},
	'U': {0xFC, 0xFC, 0x00, 0x00, 0x00, 0xFC, 0xFC, 0x00, 0x1F, 0x3F, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'V': {0x1C, 0x7C, 0xE0, 0x80, 0xE0, 0x7C, 0x1C, 0x00, 0x00, 0x03, 0x0F, 0x38, 0x0F, 0x03, 0x00, 0x00},
	'W': {0xFC, 0x00, 0xC0, 0x30, 0xC0, 0x00, 0xFC, 0x00, 0x03, 0x1C, 0x03, 0x00, 0x03, 0x1C, 0x03, 0x00},
	'X': {0x0C, 0x3C, 0xF0, 0xC0, 0xF0, 0x3C, 0x0C, 0x00, 0x30, 0x3C, 0x0F, 0x03, 0x0F, 0x3C, 0x30, 0x00},
	'Y': {0x1C, 0x3C, 0xE0, 0x80, 0xE0, 0x3C, 0x1C, 0x00, 0x00, 0x00, 0x3F, 0x3F, 0x00, 0x00, 0x00, 0x00},
	'Z': {0x0C, 0x04, 0x84, 0xC4, 0x64, 0x3C, 0x1C, 0x00, 0x38, 0x30, 0x26, 0x23, 0x21, 0x20, 0x30, 0x00},

	// ===== 常用符号 =====
	':': {0x00, 0x00, 0x30, 0x30, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x0C, 0x0C, 0x00, 0x00, 0x00, 0x00},
	'.': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x30, 0x30, 0x00, 0x00, 0x00, 0x00, 0x00},
	'-': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x00},
	'_': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00},
	'/': {0x00, 0x60, 0x10, 0x08, 0x04, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
}

func (o *OLED128x32) ShowString16(line int, x int, s string) {
	// line 只能用 0 或 1
	// 因为 16 高会占两个 page：
	// line=0 -> page 0,1
	// line=1 -> page 2,3
	if line < 0 || line > 1 {
		return
	}

	topPage := line * 2
	bottomPage := topPage + 1

	for _, ch := range s {
		f, ok := font16x8[byte(ch)]
		if !ok {
			f = font16x8[' ']
		}

		// 上半部分 8 字节
		o.dev.Write([]byte{0x00, 0xB0 + byte(topPage)})
		o.dev.Write([]byte{0x00, byte(0x00 | (x & 0x0F))})
		o.dev.Write([]byte{0x00, byte(0x10 | ((x >> 4) & 0x0F))})

		top := append([]byte{0x40}, f[0:8]...)
		o.dev.Write(top)

		// 下半部分 8 字节
		o.dev.Write([]byte{0x00, 0xB0 + byte(bottomPage)})
		o.dev.Write([]byte{0x00, byte(0x00 | (x & 0x0F))})
		o.dev.Write([]byte{0x00, byte(0x10 | ((x >> 4) & 0x0F))})

		bottom := append([]byte{0x40}, f[8:16]...)
		o.dev.Write(bottom)

		// 每个字符宽度 8 像素
		x += 8
	}
}

type OLED128x32 struct {
	dev *i2c.Dev
}

func NewOLED128x32(bus i2c.Bus, addr uint16) *OLED128x32 {
	return &OLED128x32{
		dev: &i2c.Dev{Bus: bus, Addr: addr},
	}
}

func (o *OLED128x32) Init() error {
	cmds := []byte{
		0xAE,
		0x00, 0x10,
		0x40,
		0x81, 0x7F,
		0xA1, 0xA6,
		0xA8, 0x1F,
		0xC8,
		0xD3, 0x00,
		0xD5, 0x80,
		0xD9, 0xF1,
		0xDA, 0x02,
		0xDB, 0x40,
		0x8D, 0x14,
		0xAF,
	}

	for _, c := range cmds {
		_, err := o.dev.Write([]byte{0x00, c})
		if err != nil {
			return err
		}
	}
	return nil
}

func (o *OLED128x32) Clear() {
	for page := 0; page < 4; page++ {
		o.dev.Write([]byte{0x00, 0xB0 + byte(page)})
		o.dev.Write([]byte{0x00, 0x00})
		o.dev.Write([]byte{0x00, 0x10})

		buf := make([]byte, 129)
		buf[0] = 0x40
		o.dev.Write(buf)
	}
}

func (o *OLED128x32) ShowString(line int, x int, s string) {
	if line < 0 || line > 3 {
		return
	}

	o.dev.Write([]byte{0x00, 0xB0 + byte(line)})
	o.dev.Write([]byte{0x00, byte(0x00 | (x & 0x0F))})
	o.dev.Write([]byte{0x00, byte(0x10 | ((x >> 4) & 0x0F))})

	d := []byte{0x40}
	for _, ch := range s {
		f := font8x8[byte(ch)]
		d = append(d, f[:]...)
	}
	o.dev.Write(d)
}

// 带超时的I2C设备初始化检测（1秒超时）
func initI2CDeviceWithTimeout(name string, initFunc func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	errChan := make(chan error, 1)
	go func() {
		errChan <- initFunc()
	}()

	select {
	case err := <-errChan:
		return err
	case <-ctx.Done():
		return fmt.Errorf("初始化超时(1秒)")
	}
}

// ========================================================== 播放音频============================================

func reconnectSignal(conn *signal.Connection) {
	reconnectMu.Lock()
	if reconnecting {
		reconnectMu.Unlock()
		return
	}
	reconnecting = true
	reconnectMu.Unlock()

	// 断网重连：一直重试直到连上，不再只试一次就停。
	// 退避 2s -> 5s -> 10s -> 20s -> 30s（封顶），避免断网时狂拨服务器。
	// 每轮先等本地网络就绪（waitForNetwork 最多等 10 秒），网络没回来
	// 就不拨号，直接等下一轮。连上后 OnConnect 会把 disconnectHandled
	// 和 reconnecting 清掉，允许下一次断开再处理。
	go func() {
		defer func() {
			reconnectMu.Lock()
			reconnecting = false
			reconnectMu.Unlock()
		}()

		delays := []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}
		for attempt := 1; ; attempt++ {
			idx := attempt - 1
			if idx >= len(delays) {
				idx = len(delays) - 1
			}
			delay := delays[idx]
			time.Sleep(delay)

			if !waitForNetwork(10 * time.Second) {
				log.Printf("RTC: reconnect attempt %d: network not ready, retry later", attempt)
				continue
			}

			log.Printf("RTC: reconnecting to signal server... (attempt %d)", attempt)
			if oled != nil {
				showOLEDLines("RTC RECONNECT", "TRY "+strconv.Itoa(attempt), "WAIT NETWORK", "")
			}

			err := conn.Connect()
			if err != nil {
				log.Printf("RTC: reconnect failed (attempt %d): %v", attempt, err)
				continue
			}

			// 信令重连成功就必须清掉 disconnectHandled：它只在 ICE OnConnect 时清，
			// 若重连后没有网页端连进来（无 ICE），标志会一直挂着，下一次信令断开
			// 会被 OnDisconnect 当作"已处理"忽略，整机停在离线（2026-12-13 实测）。
			disconnectHandled = false
			log.Printf("RTC: reconnected to signal server after %d attempt(s), waiting web app.", attempt)
			return
		}
	}()
}
