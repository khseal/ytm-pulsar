package main

// YouTube Music "Cast to TV" receiver: DIAL/SSDP discovery plus the YouTube
// Lounge (MDX) protocol. The phone's YouTube Music app finds the Station as a
// TV, sends a pairing code over DIAL, and then controls playback through
// www.youtube.com/api/lounge/bc/bind. Protocol reference: yt-cast-receiver
// (patrickkfkan, MIT) and peer-dial.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	yt "github.com/kkdai/youtube/v2"
)

const (
	castPort       = 8008
	castPrefix     = "/ytcr"
	loungeBase     = "https://www.youtube.com/api/lounge"
	castScreenApp  = "ytcr"
	ssdpAddr       = "239.255.255.250:1900"
	dialServiceURN = "urn:dial-multiscreen-org:service:dial:1"
)

type castConfig struct {
	DialUUID     string `json:"dial_uuid"`
	DeviceID     string `json:"device_id"`
	ScreenID     string `json:"screen_id"`
	ScreenSecret string `json:"screen_id_secret,omitempty"`
	Name         string `json:"name"`
	Theme        string `json:"theme,omitempty"`
}

type castMessage struct {
	AID     int
	Name    string
	Payload any
}

type castOut struct {
	name    string
	payload map[string]string
}

type castReceiver struct {
	s    *Server
	http *http.Client
	cfg  castConfig

	mu         sync.Mutex
	loungeTok  string
	sid        string
	gsid       string
	aid        int
	rid        int
	ofs        int
	listID     string // playlist received from the sender, "" if the queue is ours
	senders    int
	lastSig    string
	lastReport time.Time
	lastPosMS  int64 // position at lastPosAt, to notice seeks
	lastPosAt  time.Time
	sendMu     sync.Mutex
	session    context.CancelFunc
	// The lounge only pairs senders of the screen's theme: "m" for YouTube
	// Music apps, "cl" for YouTube and browsers. A DIAL launch switches it.
	theme   string
	restart bool // reconnect without backoff: the session ended on purpose

	volPending bool
}

func castEnabled() bool { return os.Getenv("YTM_ALICE_CAST") != "0" }

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func castConfigPath() string { return filepath.Join(dataDir(), "cast.json") }

func loadCastConfig() castConfig {
	var c castConfig
	if raw, e := os.ReadFile(castConfigPath()); e == nil {
		json.Unmarshal(raw, &c)
	}
	if c.DialUUID == "" {
		c.DialUUID = newUUID()
	}
	if c.DeviceID == "" {
		c.DeviceID = newUUID()
	}
	// YouTube now rejects Lounge bind without the secret issued together with
	// the screen id. An id stored by an earlier version has no secret, so the
	// next session asks for a fresh pair.
	if c.ScreenID != "" && c.ScreenSecret == "" {
		c.ScreenID = ""
	}
	if n := os.Getenv("YTM_ALICE_CAST_NAME"); n != "" {
		c.Name = n
	}
	if c.Name == "" {
		c.Name = "Яндекс Станция"
		if h, e := os.Hostname(); e == nil && strings.Contains(strings.ToLower(h), "mini2") {
			c.Name = "Яндекс Станция Мини 2"
		}
	}
	return c
}

func (c *castReceiver) saveConfig() {
	raw, _ := json.Marshal(c.cfg)
	os.WriteFile(castConfigPath()+".tmp", raw, 0600)
	os.Rename(castConfigPath()+".tmp", castConfigPath())
}

func (s *Server) castLoop(ctx context.Context) {
	if !castEnabled() {
		return
	}
	c := &castReceiver{s: s, http: &http.Client{Timeout: 0}, cfg: loadCastConfig(), theme: "m"}
	if c.cfg.Theme == "cl" {
		c.theme = "cl"
	}
	c.saveConfig()
	go c.serveDIAL(ctx)
	go c.serveSSDP(ctx)
	go c.reportLoop(ctx)
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := c.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = 5 * time.Second
		}
		c.mu.Lock()
		restart := c.restart
		c.restart = false
		c.sid, c.gsid = "", ""
		c.mu.Unlock()
		if restart {
			continue
		}
		log.Printf("cast: lounge session ended: %v; retry in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 5*time.Minute {
			backoff *= 2
		}
	}
}

// ---------- SSDP / DIAL ----------

func outboundIP(remote net.IP) net.IP {
	conn, err := net.Dial("udp4", net.JoinHostPort(remote.String(), "1900"))
	if err != nil {
		return nil
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP
}

func (c *castReceiver) location(ip net.IP) string {
	return fmt.Sprintf("http://%s:%d%s/ssdp/device-desc.xml", ip, castPort, castPrefix)
}

func (c *castReceiver) serveSSDP(ctx context.Context) {
	group, _ := net.ResolveUDPAddr("udp4", ssdpAddr)
	for ctx.Err() == nil {
		conn, err := net.ListenMulticastUDP("udp4", nil, group)
		if err != nil {
			log.Print("cast: ssdp: ", err)
			time.Sleep(10 * time.Second)
			continue
		}
		go func() { <-ctx.Done(); conn.Close() }()
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				break
			}
			req := string(buf[:n])
			if !strings.HasPrefix(req, "M-SEARCH") {
				continue
			}
			st := ""
			for _, line := range strings.Split(req, "\r\n") {
				if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "ST") {
					st = strings.TrimSpace(v)
				}
			}
			if st != dialServiceURN && st != "ssdp:all" && st != "urn:dial-multiscreen-org:device:dial:1" {
				continue
			}
			if st == "ssdp:all" {
				st = dialServiceURN
			}
			ip := outboundIP(from.IP)
			if ip == nil {
				continue
			}
			resp := "HTTP/1.1 200 OK\r\n" +
				"CACHE-CONTROL: max-age=1800\r\n" +
				"DATE: " + time.Now().UTC().Format(http.TimeFormat) + "\r\n" +
				"EXT:\r\n" +
				"LOCATION: " + c.location(ip) + "\r\n" +
				"SERVER: Linux/4.9 UPnP/1.1 ytm-alice/" + version + "\r\n" +
				"ST: " + st + "\r\n" +
				"USN: uuid:" + c.cfg.DialUUID + "::" + st + "\r\n" +
				"BOOTID.UPNP.ORG: 7337\r\nCONFIGID.UPNP.ORG: 7337\r\n\r\n"
			if out, err := net.DialUDP("udp4", nil, from); err == nil {
				out.Write([]byte(resp))
				out.Close()
			}
		}
		conn.Close()
	}
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}

func (c *castReceiver) serveDIAL(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc(castPrefix+"/ssdp/device-desc.xml", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host + castPrefix
		w.Header().Set("Content-Type", "application/xml")
		w.Header().Set("Application-URL", base+"/apps")
		w.Header().Set("Access-Control-Expose-Headers", "Location")
		fmt.Fprintf(w, `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <URLBase>%s</URLBase>
  <device>
    <deviceType>urn:dial-multiscreen-org:device:dial:1</deviceType>
    <friendlyName>%s</friendlyName>
    <manufacturer>Yandex</manufacturer>
    <modelName>ytm-alice</modelName>
    <UDN>uuid:%s</UDN>
    <serviceList><service>
      <serviceType>urn:dial-multiscreen-org:service:dial:1</serviceType>
      <serviceId>urn:dial-multiscreen-org:serviceId:dial</serviceId>
      <controlURL>/ssdp/notfound</controlURL><eventSubURL>/ssdp/notfound</eventSubURL><SCPDURL>/ssdp/notfound</SCPDURL>
    </service></serviceList>
  </device>
</root>`, xmlEscape(base), xmlEscape(c.cfg.Name), c.cfg.DialUUID)
	})
	mux.HandleFunc(castPrefix+"/apps", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc(castPrefix+"/apps/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, castPrefix+"/apps/")
		app, sub, _ := strings.Cut(rest, "/")
		if app != "YouTube" {
			http.NotFound(w, r)
			return
		}
		base := "http://" + r.Host + castPrefix
		switch {
		case r.Method == http.MethodGet && sub == "":
			c.mu.Lock()
			state := "stopped"
			if c.senders > 0 {
				state = "running"
			}
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<service xmlns="urn:dial-multiscreen-org:schemas:dial" dialVer="1.7">
  <name>YouTube</name>
  <options allowStop="false"/>
  <state>%s</state>
  <link rel="run" href="run"/>
</service>`, state)
		case r.Method == http.MethodPost && sub == "":
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
			q, _ := url.ParseQuery(string(body))
			code := q.Get("pairingCode")
			theme := q.Get("theme")
			log.Printf("cast: DIAL launch theme=%q pairing=%v", theme, code != "")
			if code == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := c.useTheme(r.Context(), theme); err != nil {
				log.Print("cast: switch theme: ", err)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if err := c.registerPairingCode(r.Context(), code); err != nil {
				log.Print("cast: register pairing code: ", err)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Location", base+"/apps/YouTube/run")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && sub == "dial_data":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	})
	srv := &http.Server{Addr: fmt.Sprintf(":%d", castPort), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); srv.Close() }()
	if err := srv.ListenAndServe(); err != nil && ctx.Err() == nil {
		log.Print("cast: DIAL server: ", err)
	}
}

// ---------- Lounge protocol ----------

func (c *castReceiver) post(ctx context.Context, u string, form url.Values) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := c.http.Do(req.WithContext(cctx))
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return b, resp.StatusCode, err
}

func parseScreenIDResponse(body []byte) (id, secret string, err error) {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "", "", errors.New("empty screen id")
	}
	if strings.HasPrefix(text, "{") {
		var v struct {
			ScreenID       string `json:"screenId"`
			ScreenIDSecret string `json:"screenIdSecret"`
		}
		if json.Unmarshal([]byte(text), &v) != nil || v.ScreenID == "" {
			return "", "", errors.New("invalid screen id JSON")
		}
		id, secret = v.ScreenID, v.ScreenIDSecret
	} else {
		id = text
	}
	if len(id) > 200 || len(secret) > 200 {
		return "", "", errors.New("screen id too long")
	}
	return id, secret, nil
}

func (c *castReceiver) generateScreenID(ctx context.Context) (string, string, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, http.MethodGet, loungeBase+"/pairing/generate_screen_id?enable_screen_id_secret_generation=true", nil)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("generate_screen_id: HTTP %d", resp.StatusCode)
	}
	id, secret, err := parseScreenIDResponse(b)
	if err != nil {
		return "", "", fmt.Errorf("generate_screen_id: %w", err)
	}
	if secret == "" {
		return "", "", errors.New("generate_screen_id: missing screen id secret")
	}
	return id, secret, nil
}

func (c *castReceiver) loungeToken(ctx context.Context) (string, int64, error) {
	b, code, err := c.post(ctx, loungeBase+"/pairing/get_lounge_token_batch", url.Values{"screen_ids": {c.cfg.ScreenID}})
	if err != nil {
		return "", 0, err
	}
	var v struct {
		Screens []struct {
			LoungeToken     string `json:"loungeToken"`
			RefreshInterval int64  `json:"refreshIntervalInMillis"`
		} `json:"screens"`
	}
	if code != 200 || json.Unmarshal(b, &v) != nil || len(v.Screens) == 0 || v.Screens[0].LoungeToken == "" {
		return "", 0, fmt.Errorf("get_lounge_token_batch: HTTP %d", code)
	}
	return v.Screens[0].LoungeToken, v.Screens[0].RefreshInterval, nil
}

// useTheme rebinds the lounge session for a sender of another theme and
// waits until the new session is ready to accept its pairing code.
func (c *castReceiver) useTheme(ctx context.Context, theme string) error {
	if theme != "m" && theme != "cl" {
		return nil
	}
	c.mu.Lock()
	if c.theme == theme {
		c.mu.Unlock()
		return nil
	}
	log.Printf("cast: lounge theme %s -> %s", c.theme, theme)
	c.theme = theme
	c.cfg.Theme = theme
	c.restart = true
	if c.session != nil {
		c.session()
	}
	c.mu.Unlock()
	c.saveConfig()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		c.mu.Lock()
		ready := !c.restart && c.sid != "" && c.gsid != ""
		c.mu.Unlock()
		if ready {
			return nil
		}
	}
	return errors.New("lounge session not ready")
}

func (c *castReceiver) registerPairingCode(ctx context.Context, code string) error {
	c.mu.Lock()
	screen := c.cfg.ScreenID
	c.mu.Unlock()
	if screen == "" {
		return errors.New("lounge session not ready")
	}
	form := url.Values{
		"access_type":  {"permanent"},
		"app":          {castScreenApp},
		"pairing_code": {code},
		"screen_id":    {screen},
		"screen_name":  {c.cfg.Name},
		"device_id":    {c.cfg.DeviceID},
	}
	c.mu.Lock()
	secret := c.cfg.ScreenSecret
	c.mu.Unlock()
	if secret != "" {
		form.Set("screenId", screen)
		form.Set("screenIdSecret", secret)
		form.Set("enforce_screen_id_secret_validation", "true")
	}
	_, status, err := c.post(ctx, loungeBase+"/pairing/register_pairing_code", form)
	if err != nil {
		return err
	}
	if status != 200 {
		return fmt.Errorf("register_pairing_code: HTTP %d", status)
	}
	return nil
}

// bindQuery builds the query string for /bc/bind. kind: init | send | rpc. Caller holds c.mu.
func (c *castReceiver) bindQuery(kind string) string {
	v := url.Values{}
	v.Set("device", "LOUNGE_SCREEN")
	v.Set("id", c.cfg.DeviceID)
	v.Set("obfuscatedGaiaId", "")
	v.Set("name", c.cfg.Name)
	v.Set("app", castScreenApp)
	v.Set("theme", c.theme)
	v.Set("capabilities", "dsp,mic,dpa,ntb")
	v.Set("cst", "m")
	v.Set("mdxVersion", "2")
	v.Set("loungeIdToken", c.loungeTok)
	v.Set("VER", "8")
	v.Set("v", "2")
	v.Set("zx", randHex(6))
	v.Set("t", "1")
	if c.cfg.ScreenSecret != "" {
		v.Set("screenIdSecret", c.cfg.ScreenSecret)
		v.Set("enforce_screen_id_secret_validation", "true")
	}
	devInfo := `{"brand":"Yandex","model":"Station","year":0,"os":"Linux","osVersion":"4.9","chipset":"","clientName":"TVHTML5","dialAdditionalDataSupportLevel":"unsupported","mdxDialServerType":"MDX_DIAL_SERVER_TYPE_UNKNOWN"}`
	switch kind {
	case "init":
		v.Set("deviceInfo", devInfo)
		v.Set("RID", strconv.Itoa(c.rid))
		v.Set("CVER", "1")
		c.rid++
	case "send":
		v.Set("deviceInfo", devInfo)
		v.Set("SID", c.sid)
		v.Set("RID", strconv.Itoa(c.rid))
		v.Set("AID", strconv.Itoa(c.aid))
		v.Set("gsessionid", c.gsid)
		c.rid++
	case "rpc":
		v.Set("RID", "rpc")
		v.Set("SID", c.sid)
		v.Set("CI", "0")
		v.Set("AID", strconv.Itoa(c.aid))
		v.Set("gsessionid", c.gsid)
		v.Set("TYPE", "xmlhttp")
	}
	return v.Encode()
}

var castMsgRe = regexp.MustCompile(`\[(\d+),\["(.+?)"(?:,(.*?))?\]\]`)

func parseCastMessages(data string) []castMessage {
	data = strings.NewReplacer("\r", "", "\n", "").Replace(data)
	var out []castMessage
	for _, m := range castMsgRe.FindAllStringSubmatch(data, -1) {
		aid, _ := strconv.Atoi(m[1])
		msg := castMessage{AID: aid, Name: m[2]}
		if m[3] != "" {
			var arr []any
			if json.Unmarshal([]byte("["+m[3]+"]"), &arr) == nil {
				if len(arr) == 1 {
					msg.Payload = arr[0]
				} else {
					msg.Payload = arr
				}
			}
		}
		out = append(out, msg)
	}
	return out
}

func (c *castReceiver) noteMessages(msgs []castMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range msgs {
		if m.AID > c.aid {
			c.aid = m.AID
		}
		switch m.Name {
		case "c":
			if a, ok := m.Payload.([]any); ok && len(a) > 0 {
				c.sid, _ = a[0].(string)
			}
		case "S":
			c.gsid, _ = m.Payload.(string)
		}
	}
}

func (c *castReceiver) runSession(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.mu.Lock()
	c.session = cancel
	c.sid, c.gsid, c.loungeTok = "", "", ""
	c.aid, c.ofs = -1, 0
	c.rid = 41000 + int(time.Now().UnixNano()%9000)
	screen := c.cfg.ScreenID
	c.mu.Unlock()

	if screen == "" {
		id, secret, err := c.generateScreenID(ctx)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.cfg.ScreenID = id
		c.cfg.ScreenSecret = secret
		c.mu.Unlock()
		c.saveConfig()
	}
	tok, refresh, err := c.loungeToken(ctx)
	if err != nil {
		// A stale screen id: start over with a fresh one next time.
		c.mu.Lock()
		c.cfg.ScreenID = ""
		c.cfg.ScreenSecret = ""
		c.mu.Unlock()
		c.saveConfig()
		return err
	}
	c.mu.Lock()
	c.loungeTok = tok
	q := c.bindQuery("init")
	c.mu.Unlock()
	body, status, err := c.post(ctx, loungeBase+"/bc/bind?"+q, url.Values{"count": {"0"}})
	if err != nil {
		return err
	}
	if status != 200 {
		if status == 403 {
			c.mu.Lock()
			c.cfg.ScreenID = ""
			c.cfg.ScreenSecret = ""
			c.mu.Unlock()
			c.saveConfig()
		}
		return fmt.Errorf("bind init: HTTP %d", status)
	}
	msgs := parseCastMessages(string(body))
	c.noteMessages(msgs)
	c.mu.Lock()
	ready := c.sid != "" && c.gsid != ""
	c.mu.Unlock()
	if !ready {
		return errors.New("bind init: no SID/gsessionid")
	}
	log.Printf("cast: lounge session ready as %q (DIAL :%d)", c.cfg.Name, castPort)
	for _, m := range msgs {
		switch m.Name {
		case "c", "S":
		case "setPlaylist", "updatePlaylist", "play", "pause", "seekTo", "next", "previous", "stopVideo", "forceDisconnect":
			// The bind replays the lounge's last state, e.g. the playlist of
			// an earlier sender; a connected remote sends its own commands.
			log.Printf("cast: skip replayed %s", m.Name)
		default:
			c.handle(ctx, m)
		}
	}
	if refresh <= 0 || refresh > int64(24*time.Hour/time.Millisecond) {
		refresh = int64(12 * time.Hour / time.Millisecond)
	}
	deadline := time.Now().Add(time.Duration(refresh) * time.Millisecond)
	failures := 0
	for ctx.Err() == nil {
		if time.Now().After(deadline) {
			return errors.New("lounge token refresh")
		}
		started := time.Now()
		err := c.poll(ctx)
		if err == nil {
			failures = 0
			continue
		}
		var rejected castBindError
		if ctx.Err() != nil || errors.As(err, &rejected) {
			return err
		}
		// Some VPNs and proxies reset a long poll that stays idle for ~20 s.
		// The session is still valid: reopen the poll instead of re-pairing.
		if time.Since(started) > 10*time.Second {
			failures = 0
		}
		if failures++; failures > 3 {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return ctx.Err()
}

const castPollIdle = 70 * time.Second

// castBindError is a bind request YouTube refused, e.g. an expired session.
type castBindError struct{ status int }

func (e castBindError) Error() string { return fmt.Sprintf("bind rpc: HTTP %d", e.status) }

// poll holds one long-poll RPC connection open and dispatches its messages.
func (c *castReceiver) poll(ctx context.Context) error {
	c.mu.Lock()
	q := c.bindQuery("rpc")
	c.mu.Unlock()
	// YouTube sends noop on an open poll every ~30 s. A proxy that drops the
	// connection without a reset leaves the poll silent forever; reopen it.
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(castPollIdle, cancel)
	defer idle.Stop()
	started := time.Now()
	req, _ := http.NewRequestWithContext(pctx, http.MethodGet, loungeBase+"/bc/bind?"+q, nil)
	resp, err := c.http.Do(req)
	if err != nil {
		log.Printf("cast: poll failed after %s: %v", time.Since(started).Round(time.Second), err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return castBindError{resp.StatusCode}
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	defer func() {
		if pctx.Err() != nil && ctx.Err() == nil {
			log.Printf("cast: poll silent for %s, reopening", castPollIdle)
		}
	}()
	for sc.Scan() {
		idle.Reset(castPollIdle)
		msgs := parseCastMessages(sc.Text())
		if len(msgs) == 0 {
			continue
		}
		c.noteMessages(msgs)
		for _, m := range msgs {
			c.handle(ctx, m)
		}
	}
	return sc.Err()
}

func (c *castReceiver) send(ctx context.Context, msgs ...castOut) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	if c.sid == "" {
		c.mu.Unlock()
		return
	}
	q := c.bindQuery("send")
	form := url.Values{"count": {strconv.Itoa(len(msgs))}, "ofs": {strconv.Itoa(c.ofs)}}
	c.ofs += len(msgs)
	c.mu.Unlock()
	for i, m := range msgs {
		p := fmt.Sprintf("req%d_", i)
		form.Set(p+"_sc", m.name)
		for k, v := range m.payload {
			form.Set(p+k, v)
		}
	}
	_, status, err := c.post(ctx, loungeBase+"/bc/bind?"+q, form)
	if err != nil || status != 200 {
		log.Printf("cast: send %s: status=%d err=%v", msgs[0].name, status, err)
		if status == 400 || status == 404 || status == 410 {
			c.mu.Lock()
			if c.session != nil {
				c.session()
			}
			c.mu.Unlock()
		}
	}
}

// ---------- state mapping ----------

func castStatus(st State) int {
	switch st.Status {
	case "playing":
		return 1
	case "paused":
		return 2
	case "buffering", "searching":
		return 3
	case "stopped", "error":
		if len(st.Queue) > 0 {
			return 4
		}
	}
	return -1
}

func (c *castReceiver) nowPlaying(st State) castOut {
	p := map[string]string{}
	if st.Index >= 0 && st.Index < len(st.Queue) && castStatus(st) != -1 {
		dur := st.Queue[st.Index].DurationMS / 1000
		pos := strconv.FormatFloat(float64(st.PositionMS)/1000, 'f', 3, 64)
		p["videoId"] = st.Queue[st.Index].ID
		p["currentTime"] = pos
		p["duration"] = strconv.FormatInt(dur, 10)
		p["state"] = strconv.Itoa(castStatus(st))
		p["cpn"] = "ytmalice"
		p["loadedTime"] = strconv.FormatInt(dur, 10)
		p["seekableStartTime"] = "0"
		p["seekableEndTime"] = strconv.FormatInt(dur, 10)
		c.mu.Lock()
		if c.listID != "" {
			p["listId"] = c.listID
			p["currentIndex"] = strconv.Itoa(st.Index)
		}
		c.mu.Unlock()
	}
	return castOut{"nowPlaying", p}
}

func (c *castReceiver) stateChange(st State) castOut {
	dur := int64(0)
	if st.Index >= 0 && st.Index < len(st.Queue) {
		dur = st.Queue[st.Index].DurationMS / 1000
	}
	return castOut{"onStateChange", map[string]string{
		"state":             strconv.Itoa(castStatus(st)),
		"currentTime":       strconv.FormatFloat(float64(st.PositionMS)/1000, 'f', 3, 64),
		"duration":          strconv.FormatInt(dur, 10),
		"loadedTime":        strconv.FormatInt(dur, 10),
		"seekableStartTime": "0",
		"seekableEndTime":   strconv.FormatInt(dur, 10),
		"cpn":               "ytmalice",
	}}
}

func navInfo(st State) castOut {
	return castOut{"onHasPreviousNextChanged", map[string]string{
		"hasPrevious": strconv.FormatBool(st.Index > 0 && len(st.Queue) > 0),
		"hasNext":     strconv.FormatBool(st.Index+1 < len(st.Queue)),
	}}
}

func readVolume() (int, bool, bool) {
	if c := pulsarAPI.Load(); c != nil {
		if level, muted, ok := c.reportedVolume(); ok {
			return level, muted, true
		}
	}
	out, err := exec.Command("amixer", "-c0", "sget", "Master").Output()
	if err != nil {
		return 0, false, false
	}
	m := regexp.MustCompile(`\[(\d+)%\]`).FindStringSubmatch(string(out))
	if m == nil {
		return 0, false, false
	}
	v, _ := strconv.Atoi(m[1])
	return v, strings.Contains(string(out), "[off]"), true
}

// A slider sends a level many times a second. One command carries the last
// level; until Pulsar confirms it, that level is what the panel and Cast show.
var volumeCtl struct {
	mu      sync.Mutex
	want    int
	at      time.Time
	pending bool
}

func requestVolume(level int) {
	level = min(max(level, 0), 100)
	volumeCtl.mu.Lock()
	volumeCtl.want, volumeCtl.at = level, time.Now()
	if volumeCtl.pending {
		volumeCtl.mu.Unlock()
		return
	}
	volumeCtl.pending = true
	volumeCtl.mu.Unlock()
	time.AfterFunc(150*time.Millisecond, func() {
		volumeCtl.mu.Lock()
		level := volumeCtl.want
		volumeCtl.pending = false
		volumeCtl.mu.Unlock()
		setAlsaVolume(level)
	})
}

func shownVolume() (int, bool, bool) {
	level, muted, ok := readVolume()
	volumeCtl.mu.Lock()
	defer volumeCtl.mu.Unlock()
	if !volumeCtl.at.IsZero() && time.Since(volumeCtl.at) < 3*time.Second {
		return volumeCtl.want, muted, true
	}
	return level, muted, ok
}

func setAlsaVolume(level int) {
	if level < 0 {
		level = 0
	}
	if level > 100 {
		level = 100
	}
	// Pulsar keeps its own volume state and would overwrite a direct ALSA change.
	if c := pulsarAPI.Load(); c != nil {
		if err := c.volume(float32(level) / 100); err != nil {
			log.Print("Pulsar volume: ", err)
		}
	}
}

// volumeMsg reports the volume. Pulsar confirms a change a moment later, so
// right after a set the requested level is reported, not the previous one.
func (c *castReceiver) volumeMsg() castOut {
	v, muted, _ := shownVolume()
	return castOut{"onVolumeChanged", map[string]string{"volume": strconv.Itoa(v), "muted": strconv.FormatBool(muted)}}
}

// setVolume applies the level once per drag and confirms it to the sender.
func (c *castReceiver) setVolume(ctx context.Context, level int) {
	requestVolume(level)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.volPending {
		return
	}
	c.volPending = true
	time.AfterFunc(150*time.Millisecond, func() {
		c.mu.Lock()
		c.volPending = false
		c.mu.Unlock()
		c.send(ctx, c.volumeMsg())
	})
}

// reportLoop pushes player changes to connected senders.
func (c *castReceiver) reportLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.mu.Lock()
		active := c.senders > 0 && c.sid != ""
		c.mu.Unlock()
		if !active {
			continue
		}
		st := c.s.snapshot()
		cur := ""
		if st.Index >= 0 && st.Index < len(st.Queue) {
			cur = st.Queue[st.Index].ID
		}
		sig := fmt.Sprintf("%s|%s|%d|%d", st.Status, cur, st.Index, len(st.Queue))
		c.mu.Lock()
		changed := sig != c.lastSig
		// A seek keeps status and track but moves the position; senders need it.
		expected := c.lastPosMS
		if st.Status == "playing" {
			expected += time.Since(c.lastPosAt).Milliseconds()
		}
		if d := st.PositionMS - expected; d > 3000 || d < -3000 {
			changed = true
		}
		c.lastPosMS, c.lastPosAt = st.PositionMS, time.Now()
		periodic := st.Status == "playing" && time.Since(c.lastReport) > 15*time.Second
		if changed || periodic {
			c.lastSig = sig
			c.lastReport = time.Now()
		}
		c.mu.Unlock()
		if changed {
			c.send(ctx, c.nowPlaying(st), c.stateChange(st), navInfo(st))
		} else if periodic {
			c.send(ctx, c.stateChange(st))
		}
	}
}

// ---------- incoming commands ----------

func pstr(p any, key string) string {
	m, ok := p.(map[string]any)
	if !ok {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

func (c *castReceiver) handle(ctx context.Context, m castMessage) {
	if m.Name != "noop" {
		log.Printf("cast: <- %s", m.Name)
	}
	st := c.s.snapshot()
	switch m.Name {
	case "loungeStatus":
		var devs []map[string]any
		json.Unmarshal([]byte(pstr(m.Payload, "devices")), &devs)
		n := 0
		for _, d := range devs {
			if d["type"] == "REMOTE_CONTROL" {
				n++
			}
		}
		c.mu.Lock()
		c.senders = n
		c.lastSig = ""
		c.mu.Unlock()
		go c.send(ctx, navInfo(st), c.nowPlaying(st), c.stateChange(st),
			castOut{"onAutoplayModeChanged", map[string]string{"autoplayMode": "UNSUPPORTED"}}, c.volumeMsg())
	case "remoteConnected":
		c.mu.Lock()
		c.senders++
		c.lastSig = ""
		c.mu.Unlock()
		go c.send(ctx, navInfo(st), c.nowPlaying(st), c.stateChange(st), c.volumeMsg())
	case "remoteDisconnected":
		c.mu.Lock()
		if c.senders > 0 {
			c.senders--
		}
		c.mu.Unlock()
	case "getNowPlaying":
		go c.send(ctx, c.nowPlaying(st))
	case "getVolume":
		go c.send(ctx, c.volumeMsg())
	case "setVolume":
		if v, err := strconv.Atoi(pstr(m.Payload, "volume")); err == nil {
			c.setVolume(ctx, v)
		}
	case "setAutoplayMode":
		go c.send(ctx, castOut{"onAutoplayModeChanged", map[string]string{"autoplayMode": "UNSUPPORTED"}})
	case "setPlaylist", "updatePlaylist":
		go c.loadPlaylist(ctx, m)
	case "play", "pause":
		action := map[string]string{"play": "resume", "pause": "pause"}[m.Name]
		go func() {
			c.s.command(ctx, request{Action: action})
			// Acknowledge at once: a sender that does not see the new state
			// soon enough seeks to resynchronise.
			st := c.s.snapshot()
			c.mu.Lock()
			c.lastSig = ""
			c.lastPosMS, c.lastPosAt = st.PositionMS, time.Now()
			c.mu.Unlock()
			c.send(ctx, c.stateChange(st))
		}()
	case "stopVideo":
		c.mu.Lock()
		c.listID = ""
		c.mu.Unlock()
		go c.s.command(ctx, request{Action: "stop"})
	case "next", "previous":
		go c.s.command(ctx, request{Action: m.Name})
	case "seekTo":
		if f, err := strconv.ParseFloat(pstr(m.Payload, "newTime"), 64); err == nil && !math.IsNaN(f) && f >= 0 && f <= 7200 {
			ms := int64(f * 1000)
			if d := ms - st.PositionMS; d > -3000 && d < 3000 && (st.Status == "playing" || st.Status == "paused") {
				// Senders resynchronise with a seek to where the track already
				// is; restarting the player for it is an audible gap.
				go c.send(ctx, c.stateChange(st))
				return
			}
			// Acknowledge at once: the sender waits for the new position.
			loading := c.stateChange(st)
			loading.payload["state"] = "3"
			loading.payload["currentTime"] = strconv.FormatFloat(f, 'f', 3, 64)
			c.mu.Lock()
			c.lastSig = ""
			c.lastPosMS, c.lastPosAt = ms, time.Now()
			c.mu.Unlock()
			go c.send(ctx, loading)
			go c.s.castSeek(ms)
		}
	}
}

func (c *castReceiver) loadPlaylist(ctx context.Context, m castMessage) {
	listID := pstr(m.Payload, "listId")
	var ids []string
	for _, id := range strings.Split(pstr(m.Payload, "videoIds"), ",") {
		if videoID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	if listID == "" || len(ids) == 0 {
		if m.Name == "updatePlaylist" {
			c.mu.Lock()
			c.listID = ""
			c.mu.Unlock()
		}
		return
	}
	// videoId is the video the sender is actually showing. currentIndex often
	// still points at the previous one, and that id may not be in videoIds yet.
	target := castPlaylistTarget(m.Name, m.Payload, ids)
	tracks := c.s.castTracks(ctx, ids)
	if target != "" {
		var found bool
		for i, t := range tracks {
			if t.ID == target {
				tracks[i] = c.s.enrichCastTrack(ctx, t)
				found = true
				break
			}
		}
		if !found {
			tracks = append(tracks, c.s.enrichCastTrack(ctx, Track{ID: target, Title: target, ThumbnailURL: fallbackThumbnail(target)}))
		}
	}
	c.mu.Lock()
	c.listID = listID
	c.lastSig = ""
	c.mu.Unlock()
	idx := -1
	for i, t := range tracks {
		if t.ID == target {
			idx = i
			break
		}
	}
	// Same video again: refresh the queue, do not restart playback.
	if idx < 0 {
		c.s.castUpdateQueue(tracks)
		go c.s.enrichCastQueue(context.Background())
		return
	}
	if st := c.s.snapshot(); st.Index >= 0 && st.Index < len(st.Queue) && st.Queue[st.Index].ID == tracks[idx].ID &&
		(st.Status == "playing" || st.Status == "paused" || st.Status == "buffering") {
		c.s.castUpdateQueue(tracks)
		go c.s.enrichCastQueue(context.Background())
		return
	}
	offset := int64(0)
	if f, err := strconv.ParseFloat(pstr(m.Payload, "currentTime"), 64); err == nil && f > 1 {
		offset = int64(f * 1000)
	}
	c.s.castPlay(tracks, idx, offset)
	go c.s.enrichCastQueue(context.Background())
}

// castPlaylistTarget is the video setPlaylist must play. updatePlaylist
// switches only when the sender selected a video; a plain update keeps
// whatever is already playing.
func castPlaylistTarget(name string, payload any, ids []string) string {
	if name == "updatePlaylist" {
		if id, ok := playlistEventVideo(payload); ok {
			return id
		}
		return ""
	}
	if id := pstr(payload, "videoId"); videoID.MatchString(id) {
		return id
	}
	idx, err := strconv.Atoi(pstr(payload, "currentIndex"))
	if err == nil && idx >= 0 && idx < len(ids) {
		return ids[idx]
	}
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func playlistEventVideo(payload any) (string, bool) {
	raw := pstr(payload, "eventDetails")
	if raw == "" {
		return "", false
	}
	var details struct {
		EventType string `json:"eventType"`
		VideoID   string `json:"videoId"`
	}
	if json.Unmarshal([]byte(raw), &details) != nil || details.EventType != "VIDEO_SELECTED" || !videoID.MatchString(details.VideoID) {
		return "", false
	}
	return details.VideoID, true
}

// castTracks resolves titles for the sender's queue; unknown ids keep a placeholder.
func (s *Server) castTracks(ctx context.Context, ids []string) []Track {
	byID := map[string]Track{}
	for start := 0; start < len(ids); start += 50 {
		end := min(start+50, len(ids))
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		d, err := s.catalog.request(cctx, "music/get_queue", map[string]any{"videoIds": ids[start:end]})
		cancel()
		if err != nil {
			log.Print("cast: get_queue: ", err)
			continue
		}
		for _, t := range parseTracks(d) {
			byID[t.ID] = t
		}
	}
	tracks := make([]Track, 0, len(ids))
	for _, id := range ids {
		if t, ok := byID[id]; ok {
			tracks = append(tracks, t)
		} else {
			tracks = append(tracks, Track{ID: id, Title: id, ThumbnailURL: fallbackThumbnail(id)})
		}
	}
	return tracks
}

// enrichCastTrack fills a cast item the Music queue does not know: a normal
// YouTube video arrives with its id as the title, no length and often no picture.
func (s *Server) enrichCastTrack(ctx context.Context, t Track) Track {
	if t.Title != "" && t.Title != t.ID && t.DurationMS > 0 && t.ThumbnailURL != "" {
		return t
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	v, err := s.catalog.trackVideo(cctx, t.ID)
	if err != nil || v == nil {
		if t.Title == "" {
			t.Title = t.ID
		}
		if t.ThumbnailURL == "" {
			t.ThumbnailURL = fallbackThumbnail(t.ID)
		}
		return t
	}
	if v.Title != "" {
		t.Title = v.Title
	}
	if v.Author != "" {
		t.Artists = v.Author
	}
	if v.Duration > 0 {
		t.DurationMS = v.Duration.Milliseconds()
	}
	if thumb := videoThumbnail(v); thumb != "" {
		t.ThumbnailURL = thumb
	} else if t.ThumbnailURL == "" {
		t.ThumbnailURL = fallbackThumbnail(t.ID)
	}
	return t
}

func videoThumbnail(v *yt.Video) string {
	if v == nil {
		return ""
	}
	best, width := "", uint(0)
	for _, thumb := range v.Thumbnails {
		u := safeThumbnail(thumb.URL)
		if u == "" {
			continue
		}
		if thumb.Width >= width {
			best, width = u, thumb.Width
		}
	}
	return best
}

func needsCastMeta(t Track) bool {
	return t.ID != "" && (t.Title == "" || t.Title == t.ID || t.ThumbnailURL == "")
}

func applyStreamMeta(t Track, src streamInfo) Track {
	if (t.Title == "" || t.Title == t.ID) && src.title != "" {
		t.Title = src.title
	}
	if t.Artists == "" && src.author != "" {
		t.Artists = src.author
	}
	if t.DurationMS == 0 && src.durationMS > 0 {
		t.DurationMS = src.durationMS
	}
	if src.thumbnail != "" && (t.ThumbnailURL == "" || t.ThumbnailURL == fallbackThumbnail(t.ID)) {
		t.ThumbnailURL = src.thumbnail
	}
	return t
}

// enrichCastQueue fills the track on screen when a cast left only its id.
// The rest of the queue is filled when playback actually reaches it.
func (s *Server) enrichCastQueue(ctx context.Context) {
	s.mu.Lock()
	g := s.generation
	if s.state.Index < 0 || s.state.Index >= len(s.state.Queue) {
		s.mu.Unlock()
		return
	}
	t := s.state.Queue[s.state.Index]
	s.mu.Unlock()
	if !needsCastMeta(t) {
		return
	}
	n := s.enrichCastTrack(ctx, t)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != g || s.state.Index < 0 || s.state.Index >= len(s.state.Queue) || s.state.Queue[s.state.Index].ID != n.ID {
		return
	}
	cur := s.state.Queue[s.state.Index]
	if n.Title == cur.Title && n.DurationMS == cur.DurationMS && n.ThumbnailURL == cur.ThumbnailURL && n.Artists == cur.Artists {
		return
	}
	s.state.Queue[s.state.Index] = n
	s.saveLocked()
}

func (s *Server) castPlay(tracks []Track, idx int, offset int64) {
	s.mu.Lock()
	s.stopLocked()
	s.queueCast = true
	s.state.Queue = tracks
	s.state.Index = idx
	s.state.PositionMS = 0
	s.state.Error = ""
	s.saveLocked()
	s.mu.Unlock()
	s.start(offset)
}

func (s *Server) castUpdateQueue(tracks []Track) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := ""
	if s.state.Index >= 0 && s.state.Index < len(s.state.Queue) {
		cur = s.state.Queue[s.state.Index].ID
	}
	for i, t := range tracks {
		if t.ID == cur {
			s.state.Queue = tracks
			s.state.Index = i
			s.saveLocked()
			return
		}
	}
}

func (s *Server) castSeek(ms int64) {
	s.command(context.Background(), request{Action: "seek", PositionMS: ms})
}
