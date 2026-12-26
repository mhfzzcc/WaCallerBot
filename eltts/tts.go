package eltts

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math/big"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAuthBaseURL   = "https://agent.hapgetaai.com"
	DefaultAIBaseURL     = "https://aiagent.hapgetaai.com"
	DefaultMailTMBaseURL = "https://api.mail.tm"
	DefaultTTSPath       = "/agent/yyfy/api/voice/tts"
	DefaultFormat        = "mp3"

	mailTMUserAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	mailTMDomainCacheTTL = 5 * time.Minute
	mailTMMaxBodyBytes   = 5 << 20 // 5 MB
	mailTMPollInterval   = 4 * time.Second
)

var (
	codeKeywordRe = regexp.MustCompile(`(?i)(?:code|kode|verif\w*|otp)(?:\s+(?:is|adalah))?[^A-Za-z0-9]{0,20}\b([A-Za-z0-9]{4})\b`)
	standalone4Re = regexp.MustCompile(`\b([A-Za-z0-9]{4})\b`)
	htmlNoiseRe   = regexp.MustCompile(`(?is)<(?:style|script)[^>]*>.*?</(?:style|script)>`)
	htmlTagRe     = regexp.MustCompile(`<[^>]+>`)

	firstNames = []string{
		"rizky", "dimas", "fajar", "arif", "bagas", "yoga", "ilham", "rafi",
		"farhan", "galih", "hendra", "kevin", "nadia", "putri", "aulia", "salsa",
		"tari", "dina", "citra", "intan", "nabila", "zahra", "melati", "indah",
		"alya", "clarissa", "alex", "ryan", "daniel", "nathan", "lucas", "ethan",
		"leo", "noah", "liam", "chloe", "hannah", "sophia", "maya", "claire",
		"sarah", "emily", "olivia", "grace", "rachel", "audrey", "felix", "ivan",
	}
	lastNames = []string{
		"pratama", "saputra", "wijaya", "kusuma", "santoso", "hidayat", "nugroho", "setiawan",
		"ramadhan", "permana", "firmansyah", "kurniawan", "maulana", "hakim", "gunawan", "suryadi",
		"wibowo", "hermawan", "utomo", "pangestu", "lestari", "rahmawati", "anggraini", "maharani",
		"safitri", "handayani", "puspita", "oktaviani", "permata", "sari", "amalia", "fitriani",
		"morgan", "carter", "parker", "miller", "anderson", "taylor", "bennett", "brooks",
		"hayes", "foster", "cooper", "reid", "turner", "walker", "collins", "stewart",
	}
)

type Session struct {
	Token    string `json:"token"`
	UserID   string `json:"userId"`
	Email    string `json:"email,omitempty"`
	Password string `json:"password,omitempty"`
	Nickname string `json:"nickname,omitempty"`
}

type Options struct {
	VoiceID      string
	ModelID      string
	OutputFormat string
	LanguageCode string
	Session      *Session
	Timeout      time.Duration
}

type Result struct {
	Audio         []byte
	ContentType   string
	CharacterCost int
	UsedUserID    string
	RawJSON       map[string]any
}

type sessionEntry struct {
	session       Session
	cooldownUntil time.Time
}

type Client struct {
	authBaseURL   string
	aiBaseURL     string
	mailTMBaseURL string
	httpClient    *http.Client

	mu               sync.Mutex
	pool             []*sessionEntry
	index            int
	domainCache      []string
	domainCacheUntil time.Time
}

func NewClient(specs []string) *Client {
	c := &Client{
		authBaseURL:   DefaultAuthBaseURL,
		aiBaseURL:     DefaultAIBaseURL,
		mailTMBaseURL: DefaultMailTMBaseURL,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
		pool: make([]*sessionEntry, 0),
	}
	c.AddAPIKeys(specs)
	return c
}

func NewClientFromEnv() *Client {
	c := NewClient(nil)
	raw := strings.TrimSpace(os.Getenv("HAPGETA_SESSIONS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("HAPGETA_TOKEN"))
	}
	if raw != "" {
		uid := strings.TrimSpace(os.Getenv("HAPGETA_USER_ID"))
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if !strings.Contains(part, ":") && !strings.Contains(part, "|") && uid != "" {
				c.AddSession(Session{Token: part, UserID: uid})
			} else {
				c.AddSessionFromSpec(part)
			}
		}
	}
	return c
}

// ParseSessionSpec menerima format "<token>:<userId>" atau "<token>|<userId>" atau "<token>".
func ParseSessionSpec(spec string) (Session, bool) {
	s := strings.TrimSpace(spec)
	if s == "" || strings.HasPrefix(s, "sk_") {
		return Session{}, false
	}
	var tok, uid string
	if strings.Contains(s, "|") {
		parts := strings.SplitN(s, "|", 2)
		tok = strings.TrimSpace(parts[0])
		uid = strings.TrimSpace(parts[1])
	} else if strings.Contains(s, ":") && !strings.HasPrefix(s, "http") {
		parts := strings.SplitN(s, ":", 2)
		tok = strings.TrimSpace(parts[0])
		uid = strings.TrimSpace(parts[1])
	} else {
		tok = s
	}
	if tok == "" {
		return Session{}, false
	}
	return Session{Token: tok, UserID: uid}, true
}

func (c *Client) AddSessionFromSpec(spec string) bool {
	sess, ok := ParseSessionSpec(spec)
	if !ok {
		return false
	}
	return c.AddSession(sess)
}

func (c *Client) AddSession(sess Session) bool {
	sess.Token = strings.TrimSpace(sess.Token)
	sess.UserID = strings.TrimSpace(sess.UserID)
	if sess.Token == "" || strings.HasPrefix(sess.Token, "sk_") {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, existing := range c.pool {
		if existing.session.Token == sess.Token {
			if sess.UserID != "" {
				existing.session.UserID = sess.UserID
			}
			if sess.Email != "" {
				existing.session.Email = sess.Email
			}
			if sess.Password != "" {
				existing.session.Password = sess.Password
			}
			if sess.Nickname != "" {
				existing.session.Nickname = sess.Nickname
			}
			existing.cooldownUntil = time.Time{}
			return false
		}
	}
	c.pool = append(c.pool, &sessionEntry{session: sess})
	return true
}

func (c *Client) SetSessions(sessions []Session) int {
	c.mu.Lock()
	c.pool = make([]*sessionEntry, 0, len(sessions))
	c.index = 0
	c.mu.Unlock()

	added := 0
	for _, s := range sessions {
		if c.AddSession(s) {
			added++
		}
	}
	return added
}

func (c *Client) AddAPIKeys(rawKeys []string) int {
	added := 0
	for _, raw := range rawKeys {
		for _, part := range strings.Split(raw, ",") {
			if c.AddSessionFromSpec(part) {
				added++
			}
		}
	}
	return added
}

func (c *Client) SetAPIKeys(rawKeys []string) int {
	c.mu.Lock()
	c.pool = make([]*sessionEntry, 0)
	c.index = 0
	c.mu.Unlock()
	return c.AddAPIKeys(rawKeys)
}

func (c *Client) RemoveSession(idx int) (Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx < 0 || idx >= len(c.pool) {
		return Session{}, false
	}
	removed := c.pool[idx].session
	c.pool = append(c.pool[:idx], c.pool[idx+1:]...)
	if c.index >= len(c.pool) {
		c.index = 0
	}
	return removed, true
}

func (c *Client) GetSessions() []Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Session, len(c.pool))
	for i, e := range c.pool {
		out[i] = e.session
	}
	return out
}

func (c *Client) SessionCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pool)
}

func (c *Client) APIKeyCount() int {
	return c.SessionCount()
}

func (c *Client) pickAvailableSession(now time.Time) (*sessionEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	n := len(c.pool)
	if n == 0 {
		return nil, errors.New("no_hapgeta_session: belum ada akun/sesi HAPGETA AI. Gunakan .haplogin, .hapauto, atau .hapset")
	}
	for offset := 0; offset < n; offset++ {
		idx := (c.index + offset) % n
		entry := c.pool[idx]
		if now.Before(entry.cooldownUntil) {
			continue
		}
		c.index = (idx + 1) % n
		return entry, nil
	}
	return nil, errors.New("no_session_available: semua sesi HAPGETA AI sedang dalam masa cooldown")
}

func (c *Client) setCooldown(entry *sessionEntry, duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	until := time.Now().Add(duration)
	if until.After(entry.cooldownUntil) {
		entry.cooldownUntil = until
	}
}

func (c *Client) invalidateDomainCache() {
	c.mu.Lock()
	c.domainCache = nil
	c.domainCacheUntil = time.Time{}
	c.mu.Unlock()
}

func (c *Client) Login(ctx context.Context, email, password string) (Session, error) {
	payload, err := json.Marshal(map[string]any{
		"authType": 1,
		"data": map[string]any{
			"email":    strings.TrimSpace(email),
			"password": password,
		},
	})
	if err != nil {
		return Session{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBaseURL+"/auth/login", bytes.NewReader(payload))
	if err != nil {
		return Session{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Session{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Session{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Session{}, fmt.Errorf("login gagal (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return Session{}, fmt.Errorf("respons login bukan JSON valid: %w", err)
	}
	data := extractDataMap(raw)
	tok := firstString(data, "token", "Token", "accessToken")
	if tok == "" {
		tok = firstString(raw, "token", "Token", "accessToken")
	}
	uid := firstString(data, "userId", "user_id", "id", "uid")
	if uid == "" {
		uid = firstString(raw, "userId", "user_id", "id", "uid")
	}
	nick := firstString(data, "nickname", "nickName", "name")
	if tok == "" {
		return Session{}, fmt.Errorf("token tidak ditemukan pada respons login: %s", strings.TrimSpace(string(body)))
	}

	sess := Session{
		Token:    tok,
		UserID:   uid,
		Email:    strings.TrimSpace(email),
		Password: password,
		Nickname: nick,
	}
	c.AddSession(sess)
	return sess, nil
}

func (c *Client) SendEmailCode(ctx context.Context, email string, codeType int) error {
	payload, err := json.Marshal(map[string]any{
		"email": strings.TrimSpace(email),
		"type":  codeType,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBaseURL+"/code/email", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("kirim kode email gagal (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *Client) Register(ctx context.Context, email, password, smsCode string) (Session, error) {
	if l := len(password); l < 8 || l > 14 {
		return Session{}, errors.New("password akun HAPGETA wajib 8 sampai 14 karakter dan mengandung huruf serta angka")
	}
	payload, err := json.Marshal(map[string]any{
		"authType": 4,
		"account":  strings.TrimSpace(email),
		"password": password,
		"smsCode":  strings.TrimSpace(smsCode),
	})
	if err != nil {
		return Session{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBaseURL+"/auth/register", bytes.NewReader(payload))
	if err != nil {
		return Session{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Session{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Session{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Session{}, fmt.Errorf("registrasi gagal (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return Session{}, fmt.Errorf("respons register bukan JSON valid: %w", err)
	}
	data := extractDataMap(raw)
	tok := firstString(data, "token", "Token", "accessToken")
	if tok == "" {
		tok = firstString(raw, "token", "Token", "accessToken")
	}
	uid := firstString(data, "userId", "user_id", "id", "uid")
	if uid == "" {
		uid = firstString(raw, "userId", "user_id", "id", "uid")
	}
	nick := firstString(data, "nickname", "nickName", "name")
	if tok == "" {
		return Session{}, fmt.Errorf("token tidak ditemukan pada respons register: %s", strings.TrimSpace(string(body)))
	}

	sess := Session{
		Token:    tok,
		UserID:   uid,
		Email:    strings.TrimSpace(email),
		Password: password,
		Nickname: nick,
	}
	c.AddSession(sess)
	return sess, nil
}

// CreateAccount membuat akun sementara via mail.tm, meminta kode verifikasi email,
// lalu mendaftarkan akun HAPGETA AI otomatis tanpa input manual.
func (c *Client) CreateAccount(ctx context.Context) (Session, error) {
	domains, err := c.mailTMGetActiveDomains(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("mail.tm domain gagal: %w", err)
	}

	chosen := domains[randomInt(0, len(domains))]
	mailPass := randomPassword(12)
	hapPass := randomPassword(10)

	var email string
	var created bool
	var lastCreateErr error
	all422 := true

	for attempt := 0; attempt < 3; attempt++ {
		candidate := generateNaturalUsername() + "@" + chosen
		finalAddr, cErr := c.mailTMCreateAccount(ctx, candidate, mailPass)
		if cErr == nil {
			email = finalAddr
			created = true
			break
		}
		lastCreateErr = cErr
		errLow := strings.ToLower(cErr.Error())
		if !strings.Contains(errLow, "http 422") {
			all422 = false
		}
		if strings.Contains(errLow, "http 429") || strings.Contains(errLow, "http 503") {
			if attempt < 2 {
				if err := sleepWithContext(ctx, 1200*time.Millisecond); err != nil {
					return Session{}, err
				}
				continue
			}
			break
		}
		if strings.Contains(errLow, "http 422") && attempt < 2 {
			if len(domains) > 1 {
				chosen = domains[randomInt(0, len(domains))]
			}
			continue
		}
		break
	}
	if !created {
		if all422 {
			c.invalidateDomainCache()
		}
		return Session{}, fmt.Errorf("mail.tm buat akun gagal: %w", lastCreateErr)
	}

	mailTok, err := c.mailTMGetToken(ctx, email, mailPass, 700*time.Millisecond)
	if err != nil {
		return Session{}, fmt.Errorf("mail.tm token gagal: %w", err)
	}
	if err := c.SendEmailCode(ctx, email, 0); err != nil {
		return Session{}, fmt.Errorf("gagal kirim kode verifikasi ke %s: %w", email, err)
	}
	code, err := c.mailTMWaitForCode(ctx, mailTok, 60*time.Second)
	if err != nil {
		return Session{}, fmt.Errorf("gagal baca kode verifikasi (%s): %w", email, err)
	}
	return c.Register(ctx, email, hapPass, code)
}

func (c *Client) mailTMDo(ctx context.Context, method, path, bearer string, bodyObj any, accept string) ([]byte, int, string, error) {
	var payload []byte
	if bodyObj != nil {
		b, err := json.Marshal(bodyObj)
		if err != nil {
			return nil, 0, "", err
		}
		payload = b
	}
	if strings.TrimSpace(accept) == "" {
		accept = "application/json"
	}

	var lastBody []byte
	var lastStatus int
	var lastCT string
	baseURL := strings.TrimRight(c.mailTMBaseURL, "/")

	for attempt := 0; attempt < 4; attempt++ {
		var r io.Reader
		if len(payload) > 0 {
			r = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, baseURL+path, r)
		if err != nil {
			return nil, 0, "", err
		}
		if len(payload) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", accept)
		req.Header.Set("User-Agent", mailTMUserAgent)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, 0, "", err
		}
		ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, mailTMMaxBodyBytes))
		resp.Body.Close()
		if readErr != nil {
			return nil, resp.StatusCode, ct, readErr
		}
		lastBody = b
		lastStatus = resp.StatusCode
		lastCT = ct

		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && attempt < 3 {
			wait := retryAfterDuration(resp.Header, time.Duration(1500*(attempt+1))*time.Millisecond)
			if err := sleepWithContext(ctx, wait); err != nil {
				return nil, resp.StatusCode, ct, err
			}
			continue
		}
		return b, resp.StatusCode, ct, nil
	}
	return lastBody, lastStatus, lastCT, nil
}

func (c *Client) mailTMGetActiveDomains(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	if len(c.domainCache) > 0 && time.Now().Before(c.domainCacheUntil) {
		out := make([]string, len(c.domainCache))
		copy(out, c.domainCache)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	type attemptSpec struct {
		path   string
		accept string
	}
	attempts := []attemptSpec{
		{path: "/domains", accept: "application/json"},
		{path: "/domains?page=1", accept: "application/ld+json"},
	}

	var lastErr error
	for i, att := range attempts {
		body, status, ct, err := c.mailTMDo(ctx, http.MethodGet, att.path, "", nil, att.accept)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("HTTP %d (path=%s ct=%s): %s", status, att.path, ct, bodySnippet(body, 220))
		}

		items, parseErr := extractHydraMembers(body)
		if parseErr != nil {
			lastErr = fmt.Errorf("path=%s accept=%s ct=%s: %w (raw=%s)", att.path, att.accept, ct, parseErr, bodySnippet(body, 220))
			trimmed := bytes.TrimSpace(body)
			if i == 0 && len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
				continue
			}
			return nil, lastErr
		}

		active := make([]string, 0, len(items))
		for _, it := range items {
			d, ok := it["domain"].(string)
			if !ok {
				continue
			}
			d = strings.TrimSpace(d)
			if d == "" {
				continue
			}
			if flag, hasFlag := it["isActive"].(bool); hasFlag && !flag {
				continue
			}
			active = append(active, d)
		}

		if len(active) > 0 {
			c.mu.Lock()
			c.domainCache = active
			c.domainCacheUntil = time.Now().Add(mailTMDomainCacheTTL)
			out := make([]string, len(active))
			copy(out, active)
			c.mu.Unlock()
			return out, nil
		}

		lastErr = fmt.Errorf("tidak ada domain aktif dari mail.tm (path=%s total=%d ct=%s raw=%s)", att.path, len(items), ct, bodySnippet(body, 220))
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("tidak ada domain aktif dari mail.tm")
}

func (c *Client) mailTMCreateAccount(ctx context.Context, email, password string) (string, error) {
	body, status, ct, err := c.mailTMDo(ctx, http.MethodPost, "/accounts", "", map[string]string{
		"address":  email,
		"password": password,
	}, "application/json")
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("HTTP %d (ct=%s): %s", status, ct, bodySnippet(body, 220))
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil {
		if addr := firstString(parsed, "address"); addr != "" {
			return addr, nil
		}
	}
	return email, nil
}

func (c *Client) mailTMGetToken(ctx context.Context, email, password string, initialDelay time.Duration) (string, error) {
	if err := sleepWithContext(ctx, initialDelay); err != nil {
		return "", err
	}

	var lastStatus int
	var lastDetail string

	for attempt := 1; attempt <= 4; attempt++ {
		body, status, _, err := c.mailTMDo(ctx, http.MethodPost, "/token", "", map[string]string{
			"address":  email,
			"password": password,
		}, "application/json")
		if err != nil {
			lastDetail = err.Error()
		} else if status >= 200 && status < 300 {
			var parsed map[string]any
			if uErr := json.Unmarshal(body, &parsed); uErr == nil {
				if tok := firstString(parsed, "token"); tok != "" {
					return tok, nil
				}
			}
			lastStatus = status
			lastDetail = bodySnippet(body, 200)
		} else {
			lastStatus = status
			var errObj map[string]any
			if json.Unmarshal(body, &errObj) == nil {
				lastDetail = firstString(errObj, "message", "hydra:description")
			}
			if lastDetail == "" {
				lastDetail = bodySnippet(body, 200)
			}
		}

		if attempt < 4 {
			if err := sleepWithContext(ctx, time.Duration(900*attempt)*time.Millisecond); err != nil {
				return "", err
			}
		}
	}
	return "", fmt.Errorf("HTTP %d: %s", lastStatus, lastDetail)
}

func (c *Client) mailTMWaitForCode(ctx context.Context, bearer string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	seenIDs := make(map[string]bool)
	var lastPollDetail string

	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		body, status, _, err := c.mailTMDo(ctx, http.MethodGet, "/messages", bearer, nil, "application/json")
		if err != nil {
			lastPollDetail = err.Error()
		} else if status < 200 || status >= 300 {
			lastPollDetail = fmt.Sprintf("HTTP %d: %s", status, bodySnippet(body, 150))
		} else if msgs, parseErr := extractHydraMembers(body); parseErr != nil {
			lastPollDetail = parseErr.Error()
		} else {
			lastPollDetail = ""
			for _, m := range msgs {
				id := firstString(m, "id", "@id")
				id = strings.TrimPrefix(id, "/messages/")
				if id == "" || seenIDs[id] {
					continue
				}
				subj := firstString(m, "subject")
				intro := firstString(m, "intro")
				if code := extractVerificationCode(subj + "\n" + intro); code != "" {
					return code, nil
				}

				if err := sleepWithContext(ctx, 300*time.Millisecond); err != nil {
					return "", err
				}
				dBody, dStatus, _, dErr := c.mailTMDo(ctx, http.MethodGet, "/messages/"+id, bearer, nil, "application/json")
				if dErr != nil || dStatus < 200 || dStatus >= 300 {
					continue
				}
				var detail map[string]any
				if json.Unmarshal(dBody, &detail) != nil {
					continue
				}
				seenIDs[id] = true
				combined := subj + "\n" + firstString(detail, "text") + "\n" + extractHTMLText(detail["html"])
				if code := extractVerificationCode(combined); code != "" {
					return code, nil
				}
			}
		}

		if time.Now().After(deadline) {
			if lastPollDetail != "" {
				return "", fmt.Errorf("timeout menunggu email kode verifikasi (status terakhir: %s)", lastPollDetail)
			}
			return "", errors.New("timeout menunggu email kode verifikasi")
		}
		if err := sleepWithContext(ctx, mailTMPollInterval); err != nil {
			return "", err
		}
	}
}

func buildMultipartTTSBody(text string, opts Options) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	if err := w.WriteField("text", text); err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(opts.VoiceID) != "" {
		if err := w.WriteField("voice_id", strings.TrimSpace(opts.VoiceID)); err != nil {
			return nil, "", err
		}
	}
	if strings.TrimSpace(opts.ModelID) != "" {
		if err := w.WriteField("model_id", strings.TrimSpace(opts.ModelID)); err != nil {
			return nil, "", err
		}
	}
	if strings.TrimSpace(opts.OutputFormat) != "" {
		if err := w.WriteField("output_format", strings.TrimSpace(opts.OutputFormat)); err != nil {
			return nil, "", err
		}
	}
	if strings.TrimSpace(opts.LanguageCode) != "" {
		if err := w.WriteField("language_code", strings.TrimSpace(opts.LanguageCode)); err != nil {
			return nil, "", err
		}
	}

	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

func (c *Client) Synthesize(ctx context.Context, text string, opts Options) (*Result, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("text is required: teks tidak boleh kosong")
	}

	reqCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	payload, contentType, err := buildMultipartTTSBody(text, opts)
	if err != nil {
		return nil, err
	}

	if opts.Session != nil && strings.TrimSpace(opts.Session.Token) != "" {
		return c.synthesizeWithSession(reqCtx, payload, contentType, *opts.Session)
	}

	maxAttempts := c.SessionCount()
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		entry, err := c.pickAvailableSession(time.Now())
		if err != nil {
			if lastErr != nil {
				return nil, fmt.Errorf("%w (terakhir: %v)", err, lastErr)
			}
			return nil, err
		}

		res, err := c.synthesizeWithSession(reqCtx, payload, contentType, entry.session)
		if err == nil {
			return res, nil
		}
		lastErr = err

		errLow := strings.ToLower(err.Error())
		if strings.Contains(errLow, "http 401") || strings.Contains(errLow, "unauthorized") || strings.Contains(errLow, "token") {
			c.setCooldown(entry, 2*time.Minute)
			continue
		}
		if strings.Contains(errLow, "http 429") || strings.Contains(errLow, "rate limit") {
			c.setCooldown(entry, 30*time.Second)
			continue
		}
		if strings.Contains(errLow, "http 402") || strings.Contains(errLow, "credit") || strings.Contains(errLow, "quota") {
			c.setCooldown(entry, 30*time.Minute)
			continue
		}
	}

	return nil, fmt.Errorf("gagal menghasilkan TTS HAPGETA: %w", lastErr)
}

func (c *Client) synthesizeWithSession(ctx context.Context, payload []byte, contentType string, sess Session) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.aiBaseURL+DefaultTTSPath, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Token", strings.TrimSpace(sess.Token))
	if strings.TrimSpace(sess.UserID) != "" {
		req.Header.Set("X-User-Id", strings.TrimSpace(sess.UserID))
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "audio/mpeg, application/json, */*")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HAPGETA TTS HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if len(respBytes) == 0 {
		return nil, errors.New("empty_audio: respons TTS HAPGETA kosong")
	}

	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	trimmed := bytes.TrimSpace(respBytes)
	if strings.Contains(strings.ToLower(ct), "application/json") || bytes.HasPrefix(trimmed, []byte("{")) {
		var parsed map[string]any
		if uErr := json.Unmarshal(trimmed, &parsed); uErr == nil {
			audioBytes, audioCT, dErr := c.extractAudioFromJSON(ctx, parsed)
			if dErr != nil {
				return nil, dErr
			}
			var cost int
			if v, ok := parsed["cost"].(float64); ok {
				cost = int(v)
			}
			return &Result{
				Audio:         audioBytes,
				ContentType:   firstStringNonEmpty(audioCT, "audio/mpeg"),
				CharacterCost: cost,
				UsedUserID:    sess.UserID,
				RawJSON:       parsed,
			}, nil
		}
	}

	return &Result{
		Audio:       respBytes,
		ContentType: firstStringNonEmpty(ct, "audio/mpeg"),
		UsedUserID:  sess.UserID,
	}, nil
}

func (c *Client) extractAudioFromJSON(ctx context.Context, m map[string]any) ([]byte, string, error) {
	candidates := []map[string]any{extractDataMap(m), m}
	for _, src := range candidates {
		for _, key := range []string{"url", "audio_url", "audioUrl", "file_url", "fileUrl", "data"} {
			u, ok := src[key].(string)
			if !ok {
				continue
			}
			u = strings.TrimSpace(u)
			if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
				if err != nil {
					return nil, "", err
				}
				resp, err := c.httpClient.Do(req)
				if err != nil {
					return nil, "", err
				}
				b, readErr := io.ReadAll(resp.Body)
				dlCT := resp.Header.Get("Content-Type")
				resp.Body.Close()
				if readErr != nil {
					return nil, "", readErr
				}
				if resp.StatusCode < 200 || resp.StatusCode >= 300 || len(b) == 0 {
					return nil, "", fmt.Errorf("gagal unduh audio dari URL (HTTP %d)", resp.StatusCode)
				}
				return b, strings.TrimSpace(dlCT), nil
			}
		}
		for _, key := range []string{"audio_base64", "audioBase64", "audio", "base64", "data"} {
			rawStr, ok := src[key].(string)
			if !ok {
				continue
			}
			clean := strings.TrimSpace(rawStr)
			if clean == "" {
				continue
			}
			mimeHint := ""
			if idx := strings.Index(clean, ","); idx != -1 && strings.Contains(clean[:idx], "base64") {
				header := clean[:idx]
				if strings.HasPrefix(header, "data:") {
					mimeHint = strings.TrimSpace(strings.Split(strings.TrimPrefix(header, "data:"), ";")[0])
				}
				clean = clean[idx+1:]
			}
			if decoded, err := base64.StdEncoding.DecodeString(clean); err == nil && len(decoded) > 100 {
				return decoded, mimeHint, nil
			}
		}
	}
	return nil, "", fmt.Errorf("respons JSON TTS tidak berisi audio: %v", m)
}

func (c *Client) SynthesizeMP3(ctx context.Context, text string, _ string) ([]byte, error) {
	res, err := c.Synthesize(ctx, text, Options{})
	if err != nil {
		return nil, err
	}
	return res.Audio, nil
}

func SaveFile(data []byte, outPath string) error {
	dir := filepath.Dir(outPath)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(outPath, data, 0o644)
}

func extractDataMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	if sub, ok := m["data"].(map[string]any); ok {
		return sub
	}
	return m
}

func extractHydraMembers(body []byte) ([]map[string]any, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("respons kosong")
	}
	var list []map[string]any
	if err := json.Unmarshal(trimmed, &list); err == nil {
		return list, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("respons bukan JSON valid: %w", err)
	}
	for _, key := range []string{"hydra:member", "member", "items", "data"} {
		rawArr, ok := obj[key].([]any)
		if !ok {
			continue
		}
		out := make([]map[string]any, 0, len(rawArr))
		for _, item := range rawArr {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out, nil
	}
	return nil, errors.New("format JSON tidak memiliki array hydra:member/member/items/data")
}

func extractHTMLText(v any) string {
	clean := func(s string) string {
		s = htmlNoiseRe.ReplaceAllString(s, " ")
		s = htmlTagRe.ReplaceAllString(s, " ")
		return html.UnescapeString(s)
	}
	switch val := v.(type) {
	case string:
		return clean(val)
	case []any:
		var b strings.Builder
		for _, it := range val {
			if s, ok := it.(string); ok {
				b.WriteString(clean(s))
				b.WriteByte('\n')
			}
		}
		return b.String()
	default:
		return ""
	}
}

func extractVerificationCode(text string) string {
	if m := codeKeywordRe.FindStringSubmatch(text); len(m) >= 2 {
		c := strings.TrimSpace(m[1])
		if !isCommonWord(c) {
			return c
		}
	}
	for _, m := range standalone4Re.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		c := m[1]
		if isCommonWord(c) {
			continue
		}
		hasDigit := false
		for _, r := range c {
			if r >= '0' && r <= '9' {
				hasDigit = true
				break
			}
		}
		if hasDigit || (c == strings.ToUpper(c)) {
			return c
		}
	}
	return ""
}

func isCommonWord(s string) bool {
	switch strings.ToLower(s) {
	case "your", "code", "kode", "this", "that", "from", "with", "mail", "have", "will", "here", "team", "http", "html", "body", "font", "size", "none", "true", "auto", "utf8", "2025", "2026", "2027":
		return true
	}
	return false
}

func generateNaturalUsername() string {
	first := firstNames[randomInt(0, len(firstNames))]
	last := lastNames[randomInt(0, len(lastNames))]
	seps := []string{".", "_", ""}
	sep := seps[randomInt(0, len(seps))]
	return fmt.Sprintf("%s%s%s%d", first, sep, last, randomInt(100, 9999))
}

func randomInt(minVal, maxVal int) int {
	if maxVal <= minVal {
		return minVal
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maxVal-minVal)))
	if err != nil {
		return minVal
	}
	return minVal + int(n.Int64())
}

func randomString(n int, alphabet string) string {
	var b strings.Builder
	b.Grow(n)
	maxVal := big.NewInt(int64(len(alphabet)))
	for i := 0; i < n; i++ {
		num, err := rand.Int(rand.Reader, maxVal)
		if err != nil {
			b.WriteByte(alphabet[i%len(alphabet)])
			continue
		}
		b.WriteByte(alphabet[num.Int64()])
	}
	return b.String()
}

func randomPassword(n int) string {
	if n < 8 {
		n = 8
	}
	if n > 14 {
		n = 14
	}
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const digits = "0123456789"
	// Pastikan selalu ada huruf dan angka sesuai aturan password HAPGETA (8-14 karakter).
	return randomString(1, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") +
		randomString(1, "0123456789") +
		randomString(n-2, letters+digits)
}

func retryAfterDuration(h http.Header, fallback time.Duration) time.Duration {
	if h == nil {
		return fallback
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return fallback
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		wait := time.Duration(secs)*time.Second + 300*time.Millisecond
		if wait > 15*time.Second {
			return 15 * time.Second
		}
		return wait
	}
	return fallback
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func bodySnippet(b []byte, maxLen int) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		case float64:
			return fmt.Sprintf("%.0f", v)
		}
	}
	return ""
}

func firstStringNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
