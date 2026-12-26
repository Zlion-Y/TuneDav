package main

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const davRealm = "TuneDav"

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"` // admin | write | read
}

func ha1Of(user, pass string) string {
	h := md5.Sum([]byte(user + ":" + davRealm + ":" + pass))
	return hex.EncodeToString(h[:])
}

func (a *App) createUser(username, pass, role string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(`INSERT INTO users(username,pass_hash,ha1,role,created_at) VALUES(?,?,?,?,?)`,
		username, string(hash), ha1Of(username, pass), role, time.Now().Unix())
	return err
}

func (a *App) checkPassword(username, pass string) *User {
	var id int64
	var hash, role string
	err := a.db.QueryRow(`SELECT id,pass_hash,role FROM users WHERE username=?`, username).Scan(&id, &hash, &role)
	if err != nil {
		return nil
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)) != nil {
		return nil
	}
	return &User{ID: id, Username: username, Role: role}
}

func randToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *App) newSession(u *User) string {
	tok := randToken(32)
	days := a.settingInt("session_days", 30)
	a.db.Exec(`INSERT INTO sessions(token,user_id,exp) VALUES(?,?,?)`,
		tok, u.ID, time.Now().Add(time.Duration(days)*24*time.Hour).Unix())
	return tok
}

func sessionToken(r *http.Request) string {
	if c, err := r.Cookie("session"); err == nil && c.Value != "" {
		return c.Value
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (a *App) sessionUser(r *http.Request) *User {
	tok := sessionToken(r)
	if tok == "" {
		return nil
	}
	var u User
	err := a.db.QueryRow(`SELECT u.id,u.username,u.role FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token=? AND s.exp>?`, tok, time.Now().Unix()).Scan(&u.ID, &u.Username, &u.Role)
	if err != nil {
		return nil
	}
	return &u
}

// Basic + Digest 鉴权（WebDAV）
func (a *App) davAuth(r *http.Request) *User {
	if u, p, ok := r.BasicAuth(); ok {
		return a.checkPassword(u, p)
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Digest ") {
		return a.checkDigest(auth, r.Method)
	}
	return nil
}

func parseDigestParams(s string) map[string]string {
	m := map[string]string{}
	s = strings.TrimPrefix(s, "Digest ")
	for _, part := range strings.Split(s, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 {
			m[kv[0]] = strings.Trim(kv[1], `"`)
		}
	}
	return m
}

func (a *App) checkDigest(auth, method string) *User {
	p := parseDigestParams(auth)
	username := p["username"]
	var id int64
	var ha1, role string
	err := a.db.QueryRow(`SELECT id,ha1,role FROM users WHERE username=?`, username).Scan(&id, &ha1, &role)
	if err != nil {
		return nil
	}
	ha2 := md5.Sum([]byte(method + ":" + p["uri"]))
	ha2s := hex.EncodeToString(ha2[:])
	var expect string
	if p["qop"] != "" {
		h := md5.Sum([]byte(strings.Join([]string{ha1, p["nonce"], p["nc"], p["cnonce"], p["qop"], ha2s}, ":")))
		expect = hex.EncodeToString(h[:])
	} else {
		h := md5.Sum([]byte(strings.Join([]string{ha1, p["nonce"], ha2s}, ":")))
		expect = hex.EncodeToString(h[:])
	}
	if subtle.ConstantTimeCompare([]byte(expect), []byte(p["response"])) != 1 {
		return nil
	}
	return &User{ID: id, Username: username, Role: role}
}

func write401(w http.ResponseWriter) {
	nonce := randToken(16)
	w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Basic realm="%s", charset="UTF-8"`, davRealm))
	w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Digest realm="%s", nonce="%s", qop="auth", algorithm=MD5`, davRealm, nonce))
	http.Error(w, "401 Unauthorized", http.StatusUnauthorized)
}

// ── IP 风控 ──
func (a *App) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if isLAN(host) && a.settingBool("trust_proxy") {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
		if xr := r.Header.Get("X-Real-IP"); xr != "" {
			return xr
		}
	}
	return host
}

func isLAN(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

var lanPrefixes struct {
	sync.Mutex
	validUntil time.Time
	networks   []netip.Prefix
}

func matchesLocalIPv6(ip netip.Addr, networks []netip.Prefix) bool {
	if !globalIPv6.Contains(ip) {
		return false
	}
	for _, network := range networks {
		if network.Bits() >= 64 && network.Contains(ip) {
			return true
		}
	}
	return false
}

// Global IPv6 addresses can be on the LAN when they share an active local subnet.
func onLocalIPv6Subnet(ipStr string) bool {
	ip, err := netip.ParseAddr(ipStr)
	if err != nil || !globalIPv6.Contains(ip) {
		return false
	}
	lanPrefixes.Lock()
	defer lanPrefixes.Unlock()
	if now := time.Now(); !now.Before(lanPrefixes.validUntil) {
		lanPrefixes.networks = nil
		lanPrefixes.validUntil = now.Add(30 * time.Second)
		interfaces, _ := net.Interfaces()
		for _, nic := range interfaces {
			if nic.Flags&net.FlagUp == 0 || nic.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
				continue
			}
			addresses, _ := nic.Addrs()
			for _, address := range addresses {
				prefix, err := netip.ParsePrefix(address.String())
				if err == nil && prefix.Bits() >= 64 && globalIPv6.Contains(prefix.Addr()) {
					lanPrefixes.networks = append(lanPrefixes.networks, prefix.Masked())
				}
			}
		}
	}
	return matchesLocalIPv6(ip, lanPrefixes.networks)
}

// 返回 false 表示拦截
func (a *App) ipAllowed(ip string) bool {
	var kind string
	err := a.db.QueryRow(`SELECT kind FROM ip_rules WHERE ip=?`, ip).Scan(&kind)
	if err == nil {
		return kind == "allow"
	}
	// 白名单存在时，未在名单内一律拦
	var allowCount int
	a.db.QueryRow(`SELECT COUNT(*) FROM ip_rules WHERE kind='allow'`).Scan(&allowCount)
	if allowCount > 0 {
		return false
	}
	if a.settingBool("lan_only") && !isLAN(ip) && !onLocalIPv6Subnet(ip) {
		return false
	}
	return true
}

type loginState struct {
	fails     int
	lockUntil time.Time
}

func (a *App) loginLocked(ip string) bool {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	st := a.loginTry[ip]
	return st != nil && time.Now().Before(st.lockUntil)
}

func (a *App) loginFailed(ip string) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	st := a.loginTry[ip]
	if st == nil {
		st = &loginState{}
		a.loginTry[ip] = st
	}
	st.fails++
	if st.fails >= 5 {
		// 指数退避：15 分钟起，每多一轮翻倍，上限 24 小时
		rounds := st.fails / 5
		lock := 15 * time.Minute << (rounds - 1)
		if lock > 24*time.Hour {
			lock = 24 * time.Hour
		}
		st.lockUntil = time.Now().Add(lock)
	}
}

func (a *App) loginSucceeded(ip string) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	delete(a.loginTry, ip)
}

// 令牌桶限速
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}
type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter() *rateLimiter { return &rateLimiter{buckets: map[string]*bucket{}} }

// 每分钟 limit 次
func (rl *rateLimiter) allow(key string, limitPerMin float64) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	b := rl.buckets[key]
	now := time.Now()
	if b == nil {
		b = &bucket{tokens: limitPerMin, last: now}
		rl.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Minutes() * limitPerMin
	if b.tokens > limitPerMin {
		b.tokens = limitPerMin
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func bcryptHash(pass string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	return string(h), err
}
