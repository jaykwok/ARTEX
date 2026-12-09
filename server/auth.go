package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	jwtKeyFilename = "jwt.key"
	authPassKey    = "auth.password_hash"
	jwtTTL         = 7 * 24 * time.Hour
	keyChars       = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	// 下限与 setup 页的前端校验一致——校验只放在前端等于没放，直接打 API 就能
	// 绕过。上限是 bcrypt 的硬限制：超过 72 字节 GenerateFromPassword 会返回
	// ErrPasswordTooLong，提前挡掉好过让用户收到一句含义不明的「密码加密失败」。
	minPasswordRunes = 8
	maxPasswordBytes = 72
)

// errDataSourceUnavailable 是密码相关读操作失败时统一的回复。这些 handler 绝不能
// 把"读不到"当成"没有设置"：authInit 曾因此在数据库报错时放行，让未认证请求覆盖
// 掉已有的管理员密码。
const errDataSourceUnavailable = "数据源暂时不可用，请稍后重试"

// validatePassword 返回空串表示通过，否则返回可直接展示给用户的中文原因。
func validatePassword(pw string) string {
	if utf8.RuneCountInString(pw) < minPasswordRunes {
		return fmt.Sprintf("密码长度至少 %d 位", minPasswordRunes)
	}
	if len(pw) > maxPasswordBytes {
		return fmt.Sprintf("密码长度不能超过 %d 字节", maxPasswordBytes)
	}
	return ""
}

// loadOrCreateJWTKey reads the 32-byte signing key from keyDir/jwt.key. keyDir is
// the project base dir (next to the executable), NOT the browsable workspace root
// (dataDir) — the signing key must never be listable/downloadable via the file
// manager. Legacy installs kept it at dataDir/jwt.key; if present there and not yet
// at the new location, it is migrated (key preserved, so sessions stay valid) and
// the old file removed so it disappears from the workspace. On first run a random
// key is generated and persisted.
func loadOrCreateJWTKey(keyDir, dataDir string) ([]byte, error) {
	path := filepath.Join(keyDir, jwtKeyFilename)
	// Migrate legacy key out of the browsable workspace dir and verify removal
	// on every startup so a prior transient delete failure never leaves a copy behind.
	if legacy := filepath.Join(dataDir, jwtKeyFilename); legacy != path {
		if _, legErr := os.Stat(legacy); legErr == nil {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				if data, rerr := os.ReadFile(legacy); rerr == nil {
					if werr := os.WriteFile(path, data, 0o600); werr != nil {
						log.Printf("[auth] WARNING: 迁移 JWT key 到 %s 失败: %v", path, werr)
					} else if rmErr := os.Remove(legacy); rmErr != nil {
						log.Printf("[auth] WARNING: 已复制 JWT key 到 %s，但清理旧文件 %s 失败: %v（下次启动将继续清理）", path, legacy, rmErr)
					} else {
						log.Printf("[auth] JWT key 已从 %s 迁移到 %s（移出可浏览工作区）", legacy, path)
					}
				}
			} else if err == nil {
				if rmErr := os.Remove(legacy); rmErr != nil {
					log.Printf("[auth] WARNING: 检测到残留旧 JWT key %s 且清理失败: %v", legacy, rmErr)
				} else {
					log.Printf("[auth] 已清理残留的旧 JWT key: %s", legacy)
				}
			}
		}
	}
	if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) >= 32 {
		return []byte(strings.TrimSpace(string(data))), nil
	}
	buf := make([]byte, 32)
	for i := range buf {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(keyChars))))
		if err != nil {
			return nil, fmt.Errorf("generate jwt key: %w", err)
		}
		buf[i] = keyChars[n.Int64()]
	}
	if err := os.WriteFile(path, buf, 0600); err != nil {
		return nil, fmt.Errorf("write jwt key: %w", err)
	}
	log.Printf("[auth] 新 JWT key 已写入 %s", path)
	return buf, nil
}

// signJWT issues a 7-day HS256 token for user ARTEX.
func signJWT(key []byte) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "ARTEX",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(jwtTTL)),
		IssuedAt:  jwt.NewNumericDate(time.Now()),
	}).SignedString(key)
}

// verifyJWT returns true when tokenStr is a valid, non-expired HS256 token.
func verifyJWT(tokenStr string, key []byte) bool {
	t, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return key, nil
	})
	return err == nil && t.Valid
}

// extractToken reads the JWT from the Authorization: Bearer header or the
// same-origin artex_token cookie. Query-string tokens are intentionally not
// accepted so credentials never enter access logs or browser history.
func extractToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if c, err := r.Cookie("artex_token"); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

// isTokenValid verifies tok against the current auth.password_hash in SQLite
// (single PK lookup so an out-of-process `artex -reset-password` revokes old
// JWTs immediately).
func (s *Server) isTokenValid(tok string) (valid bool, dbErr error) {
	if tok == "" || s == nil || s.m == nil || s.m.pg == nil {
		return false, nil
	}
	hash, _, err := s.m.pg.GetSetting(authPassKey)
	if err != nil {
		return false, err
	}
	return hash != "" && verifyJWT(tok, s.sessionKey(hash)), nil
}

func (s *Server) authRevokeSignal() <-chan struct{} {
	s.authRevokeMu.Lock()
	defer s.authRevokeMu.Unlock()
	if s.authRevokeCh == nil {
		s.authRevokeCh = make(chan struct{})
	}
	return s.authRevokeCh
}

// notifyAuthRevoked closes the current revocation broadcast channel and installs
// a fresh one, immediately cancelling every active SSE stream established before
// the credential change.
func (s *Server) notifyAuthRevoked() {
	s.authRevokeMu.Lock()
	if s.authRevokeCh != nil {
		close(s.authRevokeCh)
	}
	s.authRevokeCh = make(chan struct{})
	s.authRevokeMu.Unlock()
}

// streamAuthContext derives a per-SSE-connection context that cancels when:
//  1. the HTTP client disconnects (r.Context()),
//  2. credentials rotate in-process (notifyAuthRevoked), or
//  3. the periodic DB check detects an out-of-process password reset.
//
// In unit tests where auth is unconfigured (jwtKey empty), it returns r.Context()
// directly without spawning a watcher goroutine.
func (s *Server) streamAuthContext(r *http.Request) (context.Context, func()) {
	parent := r.Context()
	if s == nil || len(s.jwtKey) == 0 {
		return parent, func() {}
	}
	tok := extractToken(r)
	revokeCh := s.authRevokeSignal()
	ctx, cancel := context.WithCancel(parent)
	interval := s.sseAuthCheckInterval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-revokeCh:
				cancel()
				return
			case <-ticker.C:
				valid, err := s.isTokenValid(tok)
				if err != nil || !valid {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

// requireAuth wraps h with JWT validation.
// /api/auth/* and /api/health are exempt.
func (s *Server) requireAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/auth/") || p == "/api/health" {
			h.ServeHTTP(w, r)
			return
		}
		tok := extractToken(r)
		if tok == "" {
			writeErr(w, 401, "未授权")
			return
		}
		valid, err := s.isTokenValid(tok)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		if !valid {
			writeErr(w, 401, "token 无效或已过期")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// GET /api/auth/status — reports whether the admin password has been initialised.
// 读失败必须回 503 而不是 initialized:false：前端在 initialized:false 时会把用户
// 送到 /setup 去设置密码（login/page.tsx），把数据库故障包装成 200 等于把用户往
// 覆盖已有密码的路上推。
func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	hash, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	writeJSON(w, 200, map[string]any{"initialized": hash != ""})
}

// POST /api/auth/init — sets the password for the first time; rejected if already set.
func (s *Server) authInit(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	existing, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if existing != "" {
		writeErr(w, 403, "密码已设置")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := decode(r, &req); err != nil || req.Password == "" {
		writeErr(w, 400, "密码不能为空")
		return
	}
	if msg := validatePassword(req.Password); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "密码加密失败")
		return
	}
	// 用 INSERT ... ON CONFLICT DO NOTHING 而不是 upsert：上面那次 GetSetting 只是
	// 快速失败路径，真正"仅首次可设"的保证落在主键约束上。bcrypt 要跑几十毫秒，
	// 这期间别的请求完全可能先把密码设好，而读检查本身也可能因故障而失效。
	inserted, err := pg.InsertSettingIfAbsent(authPassKey, string(hash))
	if err != nil {
		writeErr(w, 500, "保存失败: "+err.Error())
		return
	}
	if !inserted {
		writeErr(w, 403, "密码已设置")
		return
	}
	tok, err := signJWT(s.sessionKey(string(hash)))
	if err != nil {
		writeErr(w, 500, "token 生成失败")
		return
	}
	writeJSON(w, 200, map[string]any{"token": tok})
}

// POST /api/auth/change-password — changes the admin password. Requires a valid
// token (this route is under /api/auth/* which requireAuth exempts, so the token
// is validated here) AND the current password.
func (s *Server) authChangePassword(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	sessionHash, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if sessionHash == "" || !verifyJWT(extractToken(r), s.sessionKey(sessionHash)) {
		writeErr(w, 401, "未授权")
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	if req.NewPassword == "" {
		writeErr(w, 400, "新密码不能为空")
		return
	}
	if msg := validatePassword(req.NewPassword); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(sessionHash), []byte(req.OldPassword)); err != nil {
		writeErr(w, 400, "当前密码错误")
		return
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "密码加密失败")
		return
	}
	updated, err := pg.CompareAndSetSetting(authPassKey, sessionHash, string(newHash))
	if err != nil {
		writeErr(w, 500, "保存失败: "+err.Error())
		return
	}
	if !updated {
		writeErr(w, 409, "密码已被其他操作更新，请重新登录后重试")
		return
	}
	s.notifyAuthRevoked()
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/auth/login — validates username/password and returns a JWT.
func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	if req.Username != "ARTEX" {
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	hash, ok, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if !ok || hash == "" {
		writeErr(w, 403, "密码未初始化，请先设置密码")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)); err != nil {
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	tok, err := signJWT(s.sessionKey(string(hash)))
	if err != nil {
		writeErr(w, 500, "token 生成失败")
		return
	}
	writeJSON(w, 200, map[string]any{"token": tok})
}

// The persisted bcrypt salt changes on every password reset, including resets to
// the same password. No password material is embedded in the JWT.
func (s *Server) sessionKey(hash string) []byte {
	mac := hmac.New(sha256.New, s.jwtKey)
	mac.Write([]byte(hash))
	return mac.Sum(nil)
}
