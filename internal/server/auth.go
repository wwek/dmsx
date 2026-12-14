package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"dmsx/internal/app"
	"dmsx/internal/version"
)

const sessionCookie = "dmsx_session"

type session struct {
	issued time.Time
	until  time.Time
}

type sessions struct {
	mu      sync.Mutex
	open    map[string]session
	limiter *loginLimiter
	// changedAt is when the operator password last changed; a session issued
	// before it is no longer valid.
	changedAt func(context.Context) time.Time
}

func newSessions(changedAt func(context.Context) time.Time) *sessions {
	return &sessions{open: map[string]session{}, limiter: newLoginLimiter(), changedAt: changedAt}
}

func (s *sessions) issue() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	now := time.Now()
	s.mu.Lock()
	s.open[token] = session{issued: now, until: now.Add(12 * time.Hour)}
	s.mu.Unlock()
	return token, nil
}

func (s *sessions) valid(ctx context.Context, token string) bool {
	s.mu.Lock()
	current, ok := s.open[token]
	s.mu.Unlock()
	if !ok {
		return false
	}
	if time.Now().After(current.until) || current.issued.Before(s.changedAt(ctx)) {
		s.drop(token)
		return false
	}
	return true
}

func (s *sessions) drop(token string) {
	s.mu.Lock()
	delete(s.open, token)
	s.mu.Unlock()
}

// requireAuth rejects API calls without a live session cookie. Static console
// files and the session endpoints stay public.
func (s *sessions) requireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if publicPath(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}
		cookie, err := c.Cookie(sessionCookie)
		if err != nil || !s.valid(c.Request.Context(), cookie) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "需要登录"})
			return
		}
		c.Next()
	}
}

func publicPath(method, path string) bool {
	switch {
	case method == http.MethodGet && (path == "/" || path == "/favicon.svg" || path == "/api/health" || path == "/api/session"):
		return true
	case method == http.MethodGet && strings.HasPrefix(path, "/assets/"):
		return true
	case (method == http.MethodPost && (path == "/api/session" || path == "/api/setup")) || (method == http.MethodDelete && path == "/api/session"):
		return true
	default:
		return false
	}
}

func registerSession(r gin.IRoutes, application *app.App, store *sessions) {
	r.GET("/api/session", func(c *gin.Context) {
		configured, err := application.OperatorConfigured(c.Request.Context())
		if err != nil {
			writeError(c, err)
			return
		}
		cookie, err := c.Cookie(sessionCookie)
		authenticated := err == nil && store.valid(c.Request.Context(), cookie)
		c.JSON(http.StatusOK, gin.H{"configured": configured, "authenticated": authenticated, "version": version.Version})
	})
	r.POST("/api/setup", func(c *gin.Context) {
		configured, err := application.OperatorConfigured(c.Request.Context())
		if err != nil {
			writeError(c, err)
			return
		}
		if !setupAllowed(c.Request, configured) {
			c.JSON(http.StatusForbidden, gin.H{"error": "首次初始化只允许在本机进行，或使用容器设置的一次性初始化令牌"})
			return
		}
		var body struct {
			Password string `json:"password"`
		}
		if !bindJSON(c, &body) {
			return
		}
		if err := application.SetOperatorPassword(c.Request.Context(), body.Password); err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"configured": true})
	})
	r.POST("/api/session", func(c *gin.Context) {
		var body struct {
			Password string `json:"password"`
		}
		if !bindJSON(c, &body) {
			return
		}
		source := clientAddr(c.Request)
		if wait, blocked := store.limiter.blocked(source, time.Now()); blocked {
			seconds := int(wait.Seconds())
			if seconds < 1 {
				seconds = 1
			}
			c.Header("Retry-After", strconv.Itoa(seconds))
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "口令错误次数过多，请稍后再试"})
			return
		}
		if err := application.CheckOperatorPassword(c.Request.Context(), body.Password); err != nil {
			if errors.Is(err, app.ErrPassword) {
				store.limiter.fail(source, time.Now())
				application.Audit(c.Request.Context(), "session.refused", "wrong password from "+source)
			}
			writeError(c, err)
			return
		}
		store.limiter.succeed(source)
		application.Audit(c.Request.Context(), "session.open", "signed in from "+source)
		token, err := store.issue()
		if err != nil {
			writeError(c, err)
			return
		}
		c.SetSameSite(http.SameSiteLaxMode)
		c.SetCookie(sessionCookie, token, 12*3600, "/", "", false, true)
		c.JSON(http.StatusOK, gin.H{"authenticated": true})
	})
	r.DELETE("/api/session", func(c *gin.Context) {
		if cookie, err := c.Cookie(sessionCookie); err == nil {
			if store.valid(c.Request.Context(), cookie) {
				application.Audit(c.Request.Context(), "session.close", "signed out from "+clientAddr(c.Request))
			}
			store.drop(cookie)
		}
		c.SetCookie(sessionCookie, "", -1, "/", "", false, true)
		c.JSON(http.StatusOK, gin.H{"authenticated": false})
	})
	r.PUT("/api/session/password", func(c *gin.Context) {
		var body struct {
			Current  string `json:"current"`
			Password string `json:"password"`
		}
		if !bindJSON(c, &body) {
			return
		}
		if err := application.ChangeOperatorPassword(c.Request.Context(), body.Current, body.Password); err != nil {
			writeError(c, err)
			return
		}
		if cookie, err := c.Cookie(sessionCookie); err == nil {
			store.drop(cookie)
		}
		c.SetCookie(sessionCookie, "", -1, "/", "", false, true)
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	registerBackupStale(r, application)
}

func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// localRequest reports whether the TCP source is the loopback interface. When
// a reverse proxy sits on the same host, its forwarded client header must also
// be loopback, otherwise the first-run setup would be open through the proxy.
func localRequest(r *http.Request) bool {
	if !isLoopback(clientAddr(r)) {
		return false
	}
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		for _, part := range strings.Split(forwarded, ",") {
			if !isLoopback(strings.TrimSpace(part)) {
				return false
			}
		}
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" && !isLoopback(real) {
		return false
	}
	return true
}

// A published container port reaches the process from the Docker bridge, not
// loopback, so a container's first-run setup would otherwise be refused. A
// one-time token in DMSX_SETUP_TOKEN, sent as X-DMSX-Setup-Token, authorizes
// that first setup and only while no operator password is set yet.
const (
	setupTokenEnv    = "DMSX_SETUP_TOKEN"
	setupTokenHeader = "X-DMSX-Setup-Token"
)

func setupAllowed(r *http.Request, configured bool) bool {
	if localRequest(r) {
		return true
	}
	if configured {
		return false
	}
	expected := strings.TrimSpace(os.Getenv(setupTokenEnv))
	presented := strings.TrimSpace(r.Header.Get(setupTokenHeader))
	if expected == "" || presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

func isLoopback(address string) bool {
	ip := net.ParseIP(address)
	return ip != nil && ip.IsLoopback()
}

func authStatus(err error) int {
	switch {
	case errors.Is(err, app.ErrPassword), errors.Is(err, app.ErrUnset):
		return http.StatusUnauthorized
	case errors.Is(err, app.ErrConfigured):
		return http.StatusConflict
	default:
		return 0
	}
}
