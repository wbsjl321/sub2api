//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const (
	embedTestSecret = "test-embed-secret-0123456789abcdef"
	embedTestAPIKey = "sk-workbench-embed-unit-test-key-0001"
)

type workbenchEmbedKeyRepo struct {
	service.APIKeyRepository
	byPlaintext map[string]*service.APIKey
}

func (r *workbenchEmbedKeyRepo) GetByKeyForAuth(_ context.Context, key string) (*service.APIKey, error) {
	k, ok := r.byPlaintext[key]
	if !ok {
		return nil, service.ErrAPIKeyNotFound
	}
	cp := *k
	return &cp, nil
}

type workbenchEmbedUserRepo struct {
	service.UserRepository
	users map[int64]*service.User
}

func (r *workbenchEmbedUserRepo) GetByID(_ context.Context, id int64) (*service.User, error) {
	u, ok := r.users[id]
	if !ok {
		return nil, service.ErrUserNotFound
	}
	cp := *u
	return &cp, nil
}

func (r *workbenchEmbedUserRepo) GetUserAvatar(_ context.Context, _ int64) (*service.UserAvatar, error) {
	return nil, nil
}

func newWorkbenchEmbedTestRouter(t *testing.T, keys map[string]*service.APIKey, users map[int64]*service.User) (*gin.Engine, *WorkbenchEmbedHandler) {
	t.Helper()
	keyRepo := &workbenchEmbedKeyRepo{byPlaintext: keys}
	userRepo := &workbenchEmbedUserRepo{users: users}
	apiKeySvc := service.NewAPIKeyService(keyRepo, userRepo, nil, nil, nil, nil, &config.Config{})
	userSvc := service.NewUserService(userRepo, nil, nil, nil)
	h := NewWorkbenchEmbedHandler(apiKeySvc, userSvc, nil)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/config", h.Config)
	router.POST("/exchange", h.Exchange)
	router.POST("/ticket", withUserSubject(7), h.CreateTicket)
	return router, h
}

func workbenchEmbedTestFixtures() (map[string]*service.APIKey, map[int64]*service.User) {
	keys := map[string]*service.APIKey{
		embedTestAPIKey: {
			ID:     9001,
			UserID: 7,
			Key:    embedTestAPIKey,
			Status: service.StatusActive,
			Name:   "AI Workbench",
			// 真实仓库的 GetByKeyForAuth 会连表把 User 填上；快照构建依赖它非空。
			User: &service.User{ID: 7, Username: "alice", Status: service.StatusActive, Balance: 12.34},
		},
	}
	users := map[int64]*service.User{
		7: {ID: 7, Username: "alice", Status: service.StatusActive, Balance: 12.34},
	}
	return keys, users
}

func postJSON(router *gin.Engine, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestWorkbenchEmbedDisabledByDefault(t *testing.T) {
	t.Setenv("WORKBENCH_EMBED_SECRET", "")
	keys, users := workbenchEmbedTestFixtures()
	router, _ := newWorkbenchEmbedTestRouter(t, keys, users)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/config", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"enabled":false`)

	// 未配置 secret 时端点不存在（404），不暴露任何接口形状。
	ticketBody := `{"key_id":9001,"api_key":"` + embedTestAPIKey + `"}`
	require.Equal(t, http.StatusNotFound, postJSON(router, "/ticket", ticketBody, nil).Code)
	exchangeBody := `{"ticket":"whatever"}`
	require.Equal(t, http.StatusNotFound, postJSON(router, "/exchange", exchangeBody, map[string]string{"X-Embed-Secret": embedTestSecret}).Code)
}

func TestWorkbenchEmbedConfigEnabled(t *testing.T) {
	t.Setenv("WORKBENCH_EMBED_SECRET", embedTestSecret)
	t.Setenv("WORKBENCH_EMBED_APP_PATH", "")
	keys, users := workbenchEmbedTestFixtures()
	router, _ := newWorkbenchEmbedTestRouter(t, keys, users)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/config", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Data struct {
			Enabled            bool   `json:"enabled"`
			AppPath            string `json:"appPath"`
			TicketTTLSeconds   int    `json:"ticketTtlSeconds"`
			ExchangeHeaderName string `json:"exchangeHeaderName"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Data.Enabled)
	require.Equal(t, "/aib", body.Data.AppPath)
	require.Equal(t, 30, body.Data.TicketTTLSeconds)
	require.Equal(t, "X-Embed-Secret", body.Data.ExchangeHeaderName)

	// appPath 只接受站内绝对路径：外链/协议相对地址都回落默认值。
	t.Setenv("WORKBENCH_EMBED_APP_PATH", "https://evil.example/aib")
	require.Equal(t, "/aib", workbenchEmbedAppPath())
	t.Setenv("WORKBENCH_EMBED_APP_PATH", "//evil.example/aib")
	require.Equal(t, "/aib", workbenchEmbedAppPath())
	t.Setenv("WORKBENCH_EMBED_APP_PATH", "/workbench")
	require.Equal(t, "/workbench", workbenchEmbedAppPath())
}

func TestWorkbenchEmbedTicketAndExchangeRoundTrip(t *testing.T) {
	t.Setenv("WORKBENCH_EMBED_SECRET", embedTestSecret)
	keys, users := workbenchEmbedTestFixtures()
	router, _ := newWorkbenchEmbedTestRouter(t, keys, users)

	ticketResp := postJSON(router, "/ticket", `{"key_id":9001,"api_key":"`+embedTestAPIKey+`"}`, nil)
	require.Equal(t, http.StatusOK, ticketResp.Code, ticketResp.Body.String())
	// 响应里绝不能回显 key 明文。
	require.NotContains(t, ticketResp.Body.String(), embedTestAPIKey)
	var parsed struct {
		Data struct {
			Ticket    string `json:"ticket"`
			ExpiresIn int    `json:"expiresIn"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(ticketResp.Body.Bytes(), &parsed))
	require.NotEmpty(t, parsed.Data.Ticket)
	require.GreaterOrEqual(t, len(parsed.Data.Ticket), 32)
	require.Equal(t, 30, parsed.Data.ExpiresIn)

	exchangeBody := `{"ticket":"` + parsed.Data.Ticket + `"}`
	// 缺 X-Embed-Secret / 错误 secret 都拒绝。
	require.Equal(t, http.StatusUnauthorized, postJSON(router, "/exchange", exchangeBody, nil).Code)
	require.Equal(t, http.StatusUnauthorized, postJSON(router, "/exchange", exchangeBody, map[string]string{"X-Embed-Secret": "wrong-secret-0123456789"}).Code)

	okResp := postJSON(router, "/exchange", exchangeBody, map[string]string{"X-Embed-Secret": embedTestSecret})
	require.Equal(t, http.StatusOK, okResp.Code, okResp.Body.String())
	var exchanged struct {
		Data struct {
			UserID   int64   `json:"userId"`
			Username string  `json:"username"`
			APIKey   string  `json:"apiKey"`
			KeyID    int64   `json:"keyId"`
			Balance  float64 `json:"balance"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(okResp.Body.Bytes(), &exchanged))
	require.Equal(t, int64(7), exchanged.Data.UserID)
	require.Equal(t, "alice", exchanged.Data.Username)
	require.Equal(t, embedTestAPIKey, exchanged.Data.APIKey)
	require.Equal(t, int64(9001), exchanged.Data.KeyID)
	require.InDelta(t, 12.34, exchanged.Data.Balance, 1e-9)

	// 单次消费：同一 ticket 再兑一次必须失败。
	again := postJSON(router, "/exchange", exchangeBody, map[string]string{"X-Embed-Secret": embedTestSecret})
	require.Equal(t, http.StatusUnauthorized, again.Code)
}

func TestWorkbenchEmbedTicketRejectsForeignOrInactiveKey(t *testing.T) {
	t.Setenv("WORKBENCH_EMBED_SECRET", embedTestSecret)
	keys, users := workbenchEmbedTestFixtures()
	otherUserKey := "sk-other-users-key-0002"
	keys[otherUserKey] = &service.APIKey{ID: 9002, UserID: 8, Key: otherUserKey, Status: service.StatusActive}
	disabledKey := "sk-disabled-key-0003"
	keys[disabledKey] = &service.APIKey{ID: 9003, UserID: 7, Key: disabledKey, Status: service.StatusAPIKeyDisabled}
	router, _ := newWorkbenchEmbedTestRouter(t, keys, users)

	// 别的用户的 key：即使拿到明文，也不能替别人建票。
	require.Equal(t, http.StatusBadRequest, postJSON(router, "/ticket", `{"key_id":9002,"api_key":"`+otherUserKey+`"}`, nil).Code)
	// key 属于自己但 key_id 对不上：拒。
	require.Equal(t, http.StatusBadRequest, postJSON(router, "/ticket", `{"key_id":1234,"api_key":"`+embedTestAPIKey+`"}`, nil).Code)
	// 停用/过期 key。
	require.Equal(t, http.StatusBadRequest, postJSON(router, "/ticket", `{"key_id":9003,"api_key":"`+disabledKey+`"}`, nil).Code)
	// 不存在的 key。
	require.Equal(t, http.StatusBadRequest, postJSON(router, "/ticket", `{"key_id":9001,"api_key":"sk-does-not-exist"}`, nil).Code)
	// 空 body / 缺字段。
	require.Equal(t, http.StatusBadRequest, postJSON(router, "/ticket", `{}`, nil).Code)
}

func TestWorkbenchEmbedExpiredTicketRejected(t *testing.T) {
	t.Setenv("WORKBENCH_EMBED_SECRET", embedTestSecret)
	keys, users := workbenchEmbedTestFixtures()
	router, h := newWorkbenchEmbedTestRouter(t, keys, users)

	// 造一张已过期的票据（绕过 TTL，直接塞进存储）：兑换必须拒。
	ticket := "expired-ticket-0123456789abcdefghijklmnop"
	ciphertext, err := sealWorkbenchEmbedTicket(workbenchEmbedTicketPayload{
		UserID:    7,
		KeyID:     9001,
		APIKey:    embedTestAPIKey,
		ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	}, embedTestSecret)
	require.NoError(t, err)
	require.NoError(t, h.storeTicket(context.Background(), ticket, ciphertext, time.Minute))

	require.Equal(t, http.StatusUnauthorized, postJSON(router, "/exchange", `{"ticket":"`+ticket+`"}`, map[string]string{"X-Embed-Secret": embedTestSecret}).Code)
	// 过期票据同样被消费掉了：再试还是 401。
	require.Equal(t, http.StatusUnauthorized, postJSON(router, "/exchange", `{"ticket":"`+ticket+`"}`, map[string]string{"X-Embed-Secret": embedTestSecret}).Code)
}

func TestWorkbenchEmbedTicketIsEncryptedAtRest(t *testing.T) {
	// ticket 存储里是密文：既不含 key 明文，也不含用户 id 等可读字段。
	ciphertext, err := sealWorkbenchEmbedTicket(workbenchEmbedTicketPayload{
		UserID:    7,
		KeyID:     9001,
		APIKey:    embedTestAPIKey,
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	}, embedTestSecret)
	require.NoError(t, err)
	require.NotContains(t, ciphertext, embedTestAPIKey)
	require.NotContains(t, ciphertext, "sk-")

	// 换一把 secret 解不开。
	_, err = openWorkbenchEmbedTicket(ciphertext, "another-secret-0123456789abcdef")
	require.Error(t, err)

	opened, err := openWorkbenchEmbedTicket(ciphertext, embedTestSecret)
	require.NoError(t, err)
	require.Equal(t, int64(7), opened.UserID)
	require.Equal(t, embedTestAPIKey, opened.APIKey)
}

func TestWorkbenchEmbedExchangeRateLimit(t *testing.T) {
	t.Setenv("WORKBENCH_EMBED_SECRET", embedTestSecret)
	keys, users := workbenchEmbedTestFixtures()
	router, _ := newWorkbenchEmbedTestRouter(t, keys, users)

	// 固定窗口限流器本身：第 limit+1 次被拒、窗口过后恢复。
	limiter := newWorkbenchFixedWindowLimiter()
	now := time.Unix(1_700_000_000, 0)
	for i := 0; i < 3; i++ {
		ok, retry := limiter.allow("ip:1.2.3.4", 3, time.Minute, now)
		require.True(t, ok)
		require.Zero(t, retry)
	}
	ok, retry := limiter.allow("ip:1.2.3.4", 3, time.Minute, now)
	require.False(t, ok)
	require.Equal(t, 60, retry)
	ok, _ = limiter.allow("ip:1.2.3.4", 3, time.Minute, now.Add(time.Minute))
	require.True(t, ok)

	// 兑换端点确实挂了限流：连续错误 secret 打满上限后回 429。
	for i := 0; i < workbenchEmbedExchangeLimit; i++ {
		w := postJSON(router, "/exchange", `{"ticket":"x"}`, map[string]string{"X-Embed-Secret": embedTestSecret})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	}
	limited := postJSON(router, "/exchange", `{"ticket":"x"}`, map[string]string{"X-Embed-Secret": embedTestSecret})
	require.Equal(t, http.StatusTooManyRequests, limited.Code)
	require.NotEmpty(t, limited.Header().Get("Retry-After"))
}

func TestWorkbenchEmbedMemoryTicketStoreSingleUseAndBounded(t *testing.T) {
	store := newWorkbenchMemoryTickets()
	store.put("k", "v", time.Minute)
	val, ok, err := store.take("k")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "v", val)
	_, ok, _ = store.take("k")
	require.False(t, ok)

	store.put("expired", "v", -time.Second)
	_, ok, _ = store.take("expired")
	require.False(t, ok)

	// 存储写满时不挤掉未过期的票据：新票据写不进去（兑换时按失效处理）。
	for i := 0; i < workbenchMemoryTicketLimit; i++ {
		store.put("fill-"+strings.Repeat("x", i%4)+string(rune('a'+i%26))+time.Now().String()+string(rune(i)), "v", time.Minute)
	}
	store.put("overflow", "v", time.Minute)
	_, ok, _ = store.take("overflow")
	require.False(t, ok)
}

func TestWorkbenchEmbedRedisTicketStoreSingleUseAndTTL(t *testing.T) {
	mini := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	keys, users := workbenchEmbedTestFixtures()
	keyRepo := &workbenchEmbedKeyRepo{byPlaintext: keys}
	userRepo := &workbenchEmbedUserRepo{users: users}
	apiKeySvc := service.NewAPIKeyService(keyRepo, userRepo, nil, nil, nil, nil, &config.Config{})
	h := NewWorkbenchEmbedHandler(apiKeySvc, service.NewUserService(userRepo, nil, nil, nil), rdb)

	ctx := context.Background()
	require.NoError(t, h.storeTicket(ctx, "redis-ticket-1", "ciphertext-1", 30*time.Second))

	// 存储键不是 ticket 原文（不可枚举），值是密文。
	keysInRedis := mini.Keys()
	require.Len(t, keysInRedis, 1)
	require.NotContains(t, keysInRedis[0], "redis-ticket-1")
	val, ok, err := h.consumeTicket(ctx, "redis-ticket-1")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "ciphertext-1", val)

	// GetDel：第二次取不到（单次消费）。
	_, ok, err = h.consumeTicket(ctx, "redis-ticket-1")
	require.NoError(t, err)
	require.False(t, ok)

	// TTL：30 秒后过期。
	require.NoError(t, h.storeTicket(ctx, "redis-ticket-2", "ciphertext-2", 30*time.Second))
	mini.FastForward(31 * time.Second)
	_, ok, _ = h.consumeTicket(ctx, "redis-ticket-2")
	require.False(t, ok)
}
