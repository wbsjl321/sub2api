package handler

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// WorkbenchEmbedHandler 让「AI Workbench」（独立部署的 ai-image-workbench 整站）
// 以 Sub2API 的账号与余额运行时的账号交接：
//
//	① 创建 ticket（浏览器，JWT）：页面已把用户的专用 API Key 明文拿到手里（创建/轮换回执），
//	   把 key_id + api_key 交来；这里校验这把 key 确实属于当前登录用户且可用，
//	   把 {userID, keyID, apiKey} 加密封进一次性 ticket（TTL 30s，单次消费）。
//	② 兑换（服务间）：AI Workbench 后端带 X-Embed-Secret 来兑换 ticket，拿回
//	   {userId, username, apiKey, keyId, balance}，之后所有 /v1 调用都用这把用户 key。
//
// 安全约束：
//   - ticket 只随机、不透明；不进 URL、不进日志；网关/反代访问日志里也看不到 key 明文。
//   - apiKey 在存储里是 AES-256-GCM 密文，密钥由 WORKBENCH_EMBED_SECRET 派生（不落库）。
//   - 未配置 WORKBENCH_EMBED_SECRET（或显式关闭）时，三个端点一律 404，默认关闭。
//   - X-Embed-Secret 用常量时间比较；兑换端点带按 IP 的固定窗口限流。
//   - JWT 只用于创建 ticket 这一步（走标准 jwtAuth 中间件，浏览器同源调用，不跨 IP/UA）。
//     服务端从不用用户 JWT 调其它接口（避免 Sub2API 的会话 IP/UA 指纹绑定）。
const (
	workbenchEmbedSecretHeader = "X-Embed-Secret"
	workbenchEmbedMaxBodyBytes = 8 << 10
	workbenchEmbedTicketBytes  = 32
	workbenchEmbedDefaultTTL   = 30 * time.Second
	workbenchEmbedMinTTL       = 5 * time.Second
	workbenchEmbedMaxTTL       = 120 * time.Second
	workbenchEmbedKeyPrefix    = "wbembed:ticket:"
	workbenchEmbedDefaultPath  = "/aib"
	workbenchEmbedMinSecretLen = 16
	// 兑换端点按 IP 的限流：每分钟 120 次，足够正常交接（一个用户一次登录一次兑换）。
	workbenchEmbedExchangeLimit  = 120
	workbenchEmbedExchangeWindow = time.Minute
)

// workbenchEmbedTicketPayload 是 ticket 里面唯一的内容（整体加密）。
type workbenchEmbedTicketPayload struct {
	UserID    int64  `json:"u"`
	KeyID     int64  `json:"k"`
	APIKey    string `json:"a"`
	ExpiresAt int64  `json:"e"`
}

type workbenchEmbedTicketRequest struct {
	KeyID  int64  `json:"key_id"`
	APIKey string `json:"api_key"`
}

type workbenchEmbedExchangeRequest struct {
	Ticket string `json:"ticket"`
}

// WorkbenchEmbedHandler 见文件头注释。
type WorkbenchEmbedHandler struct {
	apiKeys *service.APIKeyService
	users   *service.UserService
	redis   *redis.Client
	memory  *workbenchMemoryTickets
	limiter *workbenchFixedWindowLimiter
}

// NewWorkbenchEmbedHandler 构造交接处理器。redisClient 为 nil 时退化为单进程内存票据
// （只适合单实例；多实例/生产必须配 Redis，否则 ticket 跨实例无法兑换）。
func NewWorkbenchEmbedHandler(apiKeys *service.APIKeyService, users *service.UserService, redisClient *redis.Client) *WorkbenchEmbedHandler {
	return &WorkbenchEmbedHandler{
		apiKeys: apiKeys,
		users:   users,
		redis:   redisClient,
		memory:  newWorkbenchMemoryTickets(),
		limiter: newWorkbenchFixedWindowLimiter(),
	}
}

// workbenchEmbedSecret 返回共享密钥；空或过短（<16）一律按「未启用」处理。
func workbenchEmbedSecret() string {
	secret := strings.TrimSpace(os.Getenv("WORKBENCH_EMBED_SECRET"))
	if len(secret) < workbenchEmbedMinSecretLen {
		return ""
	}
	return secret
}

// workbenchEmbedEnabled 默认关闭：有足够长的 secret 且没被显式关掉才算开。
func workbenchEmbedEnabled() bool {
	if workbenchEmbedSecret() == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WORKBENCH_EMBED_ENABLED"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// workbenchEmbedAppPath 是 iframe 指向的站内路径（同源、以 / 开头的绝对路径）。
func workbenchEmbedAppPath() string {
	raw := strings.TrimSpace(os.Getenv("WORKBENCH_EMBED_APP_PATH"))
	if raw == "" {
		return workbenchEmbedDefaultPath
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "://") ||
		strings.Contains(raw, "\\") || strings.ContainsAny(raw, "\r\n\t \"'") {
		return workbenchEmbedDefaultPath
	}
	if len(raw) > 200 {
		return workbenchEmbedDefaultPath
	}
	return raw
}

func workbenchEmbedTicketTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WORKBENCH_EMBED_TICKET_TTL_SECONDS"))
	if raw == "" {
		return workbenchEmbedDefaultTTL
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		return workbenchEmbedDefaultTTL
	}
	ttl := time.Duration(seconds) * time.Second
	if ttl < workbenchEmbedMinTTL {
		return workbenchEmbedMinTTL
	}
	if ttl > workbenchEmbedMaxTTL {
		return workbenchEmbedMaxTTL
	}
	return ttl
}

// ==================== 票据加解密 ====================

func workbenchEmbedSealKey(secret string) []byte {
	sum := sha256.Sum256([]byte("sub2api-workbench-embed-ticket-v1:" + secret))
	return sum[:]
}

func sealWorkbenchEmbedTicket(payload workbenchEmbedTicketPayload, secret string) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(workbenchEmbedSealKey(secret))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, raw, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openWorkbenchEmbedTicket(ciphertext, secret string) (workbenchEmbedTicketPayload, error) {
	var payload workbenchEmbedTicketPayload
	raw, err := base64.RawURLEncoding.DecodeString(ciphertext)
	if err != nil {
		return payload, err
	}
	block, err := aes.NewCipher(workbenchEmbedSealKey(secret))
	if err != nil {
		return payload, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return payload, err
	}
	if len(raw) < gcm.NonceSize() {
		return payload, errors.New("ticket too short")
	}
	nonce, sealed := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, sealed, nil)
	if err != nil {
		return payload, err
	}
	if err := json.Unmarshal(plain, &payload); err != nil {
		return payload, err
	}
	if payload.UserID <= 0 || payload.KeyID <= 0 || payload.APIKey == "" {
		return payload, errors.New("ticket payload incomplete")
	}
	return payload, nil
}

func newWorkbenchEmbedTicket() (string, error) {
	buf := make([]byte, workbenchEmbedTicketBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// ==================== 票据存储（Redis 优先 / 内存兜底） ====================

func workbenchEmbedRedisKey(ticket string) string {
	sum := sha256.Sum256([]byte("wb-ticket:" + ticket))
	return workbenchEmbedKeyPrefix + hex.EncodeToString(sum[:])
}

func (h *WorkbenchEmbedHandler) storeTicket(ctx context.Context, ticket, ciphertext string, ttl time.Duration) error {
	key := workbenchEmbedRedisKey(ticket)
	if h.redis != nil {
		return h.redis.Set(ctx, key, ciphertext, ttl).Err()
	}
	h.memory.put(key, ciphertext, ttl)
	return nil
}

// consumeTicket 原子地读出并删除（一次性）。返回 (密文, 是否命中, 错误)。
func (h *WorkbenchEmbedHandler) consumeTicket(ctx context.Context, ticket string) (string, bool, error) {
	key := workbenchEmbedRedisKey(ticket)
	if h.redis != nil {
		val, err := h.redis.GetDel(ctx, key).Result()
		if errors.Is(err, redis.Nil) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return val, true, nil
	}
	return h.memory.take(key)
}

type workbenchMemoryTicket struct {
	value     string
	expiresAt time.Time
}

// workbenchMemoryTickets 是无 Redis 部署（单进程）时的兜底存储。
// 有界：满了先清过期，仍满则拒绝新票据（不驱逐未过期票据，避免把别人的 ticket 挤掉）。
type workbenchMemoryTickets struct {
	mu    sync.Mutex
	items map[string]workbenchMemoryTicket
}

const workbenchMemoryTicketLimit = 4096

func newWorkbenchMemoryTickets() *workbenchMemoryTickets {
	return &workbenchMemoryTickets{items: make(map[string]workbenchMemoryTicket)}
}

func (m *workbenchMemoryTickets) put(key, value string, ttl time.Duration) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.items) >= workbenchMemoryTicketLimit {
		for k, item := range m.items {
			if !item.expiresAt.After(now) {
				delete(m.items, k)
			}
		}
		if len(m.items) >= workbenchMemoryTicketLimit {
			return
		}
	}
	m.items[key] = workbenchMemoryTicket{value: value, expiresAt: now.Add(ttl)}
}

func (m *workbenchMemoryTickets) take(key string) (string, bool, error) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[key]
	if !ok {
		return "", false, nil
	}
	delete(m.items, key)
	if !item.expiresAt.After(now) {
		return "", false, nil
	}
	return item.value, true, nil
}

// ==================== 按 IP 的固定窗口限流 ====================

type workbenchFixedWindow struct {
	count   int
	resetAt time.Time
}

type workbenchFixedWindowLimiter struct {
	mu      sync.Mutex
	windows map[string]workbenchFixedWindow
}

const workbenchLimiterMaxKeys = 4096

func newWorkbenchFixedWindowLimiter() *workbenchFixedWindowLimiter {
	return &workbenchFixedWindowLimiter{windows: make(map[string]workbenchFixedWindow)}
}

// allow 返回是否放行，以及需等待的秒数（被限流时）。
func (l *workbenchFixedWindowLimiter) allow(key string, limit int, window time.Duration, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	hit, ok := l.windows[key]
	if !ok || !now.Before(hit.resetAt) {
		if len(l.windows) >= workbenchLimiterMaxKeys {
			for k, item := range l.windows {
				if !now.Before(item.resetAt) {
					delete(l.windows, k)
				}
			}
		}
		l.windows[key] = workbenchFixedWindow{count: 1, resetAt: now.Add(window)}
		return true, 0
	}
	hit.count++
	l.windows[key] = hit
	if hit.count <= limit {
		return true, 0
	}
	retry := int(hit.resetAt.Sub(now).Seconds())
	if retry < 1 {
		retry = 1
	}
	return false, retry
}

// ==================== HTTP 处理 ====================

// Config 公开配置（无需登录）：前端据此决定是否走「嵌入 AI Workbench」分支。
//
//	GET /api/v1/embed/workbench/config
func (h *WorkbenchEmbedHandler) Config(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !workbenchEmbedEnabled() {
		response.Success(c, gin.H{"enabled": false})
		return
	}
	response.Success(c, gin.H{
		"enabled":            true,
		"appPath":            workbenchEmbedAppPath(),
		"ticketTtlSeconds":   int(workbenchEmbedTicketTTL() / time.Second),
		"exchangeHeaderName": workbenchEmbedSecretHeader,
	})
}

// CreateTicket 用当前登录用户的 JWT 创建一次性交接票据。
//
//	POST /api/v1/embed/workbench/ticket   （jwtAuth + 身份校验限流）
//	body: {"key_id": 123, "api_key": "sk-..."}
//	resp: {"ticket": "...", "expiresIn": 30}
//
// 请求体里带 key 明文：不进审计库、不进日志、不回显。
func (h *WorkbenchEmbedHandler) CreateTicket(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !workbenchEmbedEnabled() {
		response.Error(c, http.StatusNotFound, "workbench embed is not enabled")
		return
	}
	// 请求体含用户 API key 明文：整体跳过审计（纵深防御，即使路由进了审计白名单）。
	middleware2.SkipAudit(c)

	if h.apiKeys == nil || h.users == nil {
		response.Error(c, http.StatusServiceUnavailable, "workbench embed is unavailable")
		return
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, workbenchEmbedMaxBodyBytes)
	var req workbenchEmbedTicketRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if req.KeyID <= 0 || apiKey == "" || len(apiKey) > service.MaxAPIKeyCredentialBytes {
		response.BadRequest(c, "key_id and api_key are required")
		return
	}

	ctx := c.Request.Context()
	key, err := h.apiKeys.GetByKey(ctx, apiKey)
	if err != nil || key == nil || key.ID != req.KeyID || key.UserID != subject.UserID {
		// 不区分「不存在 / 不是你的 / 格式不对」：都不该给探测者额外信息。
		response.BadRequest(c, "api key is not valid for this user")
		return
	}
	if key.TeamID != nil {
		response.BadRequest(c, "team api keys are not supported")
		return
	}
	if !key.IsActive() || key.IsExpired() || key.IsQuotaExhausted() {
		response.BadRequest(c, "api key is not active")
		return
	}

	ttl := workbenchEmbedTicketTTL()
	ticket, err := newWorkbenchEmbedTicket()
	if err != nil {
		response.Error(c, http.StatusInternalServerError, "failed to create ticket")
		return
	}
	payload := workbenchEmbedTicketPayload{
		UserID:    subject.UserID,
		KeyID:     key.ID,
		APIKey:    apiKey,
		ExpiresAt: time.Now().Add(ttl).Unix(),
	}
	ciphertext, err := sealWorkbenchEmbedTicket(payload, workbenchEmbedSecret())
	if err != nil {
		response.Error(c, http.StatusInternalServerError, "failed to create ticket")
		return
	}
	if err := h.storeTicket(ctx, ticket, ciphertext, ttl); err != nil {
		response.Error(c, http.StatusServiceUnavailable, "ticket storage unavailable")
		return
	}
	response.Success(c, gin.H{"ticket": ticket, "expiresIn": int(ttl / time.Second)})
}

// Exchange 服务间兑换票据。只接受带正确 X-Embed-Secret 的调用（AI Workbench 后端）。
//
//	POST /api/v1/embed/workbench/exchange   （无 JWT；X-Embed-Secret）
//	body: {"ticket": "..."}
//	resp: {"userId": 1, "username": "u", "apiKey": "sk-...", "keyId": 123, "balance": 12.34}
func (h *WorkbenchEmbedHandler) Exchange(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !workbenchEmbedEnabled() {
		response.Error(c, http.StatusNotFound, "workbench embed is not enabled")
		return
	}
	middleware2.SkipAudit(c)

	secret := workbenchEmbedSecret()
	provided := c.GetHeader(workbenchEmbedSecretHeader)
	if subtle.ConstantTimeCompare([]byte(provided), []byte(secret)) != 1 {
		response.Error(c, http.StatusUnauthorized, "invalid embed secret")
		return
	}
	if allowed, retry := h.limiter.allow("exchange:"+c.ClientIP(), workbenchEmbedExchangeLimit, workbenchEmbedExchangeWindow, time.Now()); !allowed {
		c.Header("Retry-After", strconv.Itoa(retry))
		response.Error(c, http.StatusTooManyRequests, "too many exchange requests")
		return
	}
	if h.users == nil {
		response.Error(c, http.StatusServiceUnavailable, "workbench embed is unavailable")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, workbenchEmbedMaxBodyBytes)
	var req workbenchEmbedExchangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}
	ticket := strings.TrimSpace(req.Ticket)
	if ticket == "" || len(ticket) > 512 {
		response.BadRequest(c, "ticket is required")
		return
	}

	ctx := c.Request.Context()
	ciphertext, found, err := h.consumeTicket(ctx, ticket)
	if err != nil {
		response.Error(c, http.StatusServiceUnavailable, "ticket storage unavailable")
		return
	}
	if !found {
		// 票据不存在/已用过/已过期：统一一句话，不区分（不给重放探测线索）。
		response.Error(c, http.StatusUnauthorized, "ticket is invalid or expired")
		return
	}
	payload, err := openWorkbenchEmbedTicket(ciphertext, secret)
	if err != nil || time.Now().Unix() > payload.ExpiresAt {
		response.Error(c, http.StatusUnauthorized, "ticket is invalid or expired")
		return
	}

	user, err := h.users.GetProfile(ctx, payload.UserID)
	if err != nil || user == nil || !user.IsActive() {
		response.Error(c, http.StatusForbidden, "user is not active")
		return
	}

	response.Success(c, gin.H{
		"userId":   user.ID,
		"username": user.Username,
		"apiKey":   payload.APIKey,
		"keyId":    payload.KeyID,
		"balance":  user.Balance,
	})
}
