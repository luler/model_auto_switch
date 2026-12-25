package middleware

import (
	"gin_base/app/appconfig"
	"gin_base/app/model"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

const authAPIKeyContextKey = "openai_auth_api_key"

// APIKeyEntry 运行时只读 API Key 索引条目（配置 + 无锁原子最后使用时间戳）
type APIKeyEntry struct {
	Config   appconfig.APIKeyConfig
	LastUsed *atomic.Int64 // Unix 秒级时间戳，0 表示尚未使用
}

// APIKeyLookup 定义动态获取只读 API Key 索引快照的接口
type APIKeyLookup interface {
	APIKeySnapshot() map[string]APIKeyEntry
	MarkKeyUsageDirty()
}

func abortUnauthorized(c *gin.Context, errType, message string) {
	c.JSON(http.StatusUnauthorized, model.NewOpenAIError(message, errType, nil))
	c.Abort()
}

// OpenAIAuth 动态 API Key 认证中间件（无锁热重载 + 模型权限传递 + 无锁使用时间记录）
func OpenAIAuth(lookup APIKeyLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		if lookup == nil {
			c.Next()
			return
		}

		// 单次原子快照读取：未配置任何 API Key 时不启用鉴权
		keyMap := lookup.APIKeySnapshot()
		if len(keyMap) == 0 {
			c.Next()
			return
		}

		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			abortUnauthorized(c, "invalid_request_error", "Missing Authorization header")
			return
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
			abortUnauthorized(c, "invalid_request_error", "Invalid Authorization header format. Expected: Bearer <api_key>")
			return
		}

		entry, exists := keyMap[strings.TrimSpace(parts[1])]
		if !exists {
			abortUnauthorized(c, "invalid_api_key", "Invalid API key")
			return
		}
		if !entry.Config.IsEnabled() {
			abortUnauthorized(c, "invalid_api_key", "API key is disabled")
			return
		}

		// 同秒内仅一次原子读，避免高并发下的写争用和磁盘 I/O
		if entry.LastUsed != nil {
			now := time.Now().Unix()
			if entry.LastUsed.Load() != now {
				entry.LastUsed.Store(now)
				lookup.MarkKeyUsageDirty()
			}
		}

		c.Set(authAPIKeyContextKey, entry.Config)
		c.Next()
	}
}

// GetAuthAPIKey 从请求上下文获取已认证的 API Key 配置
func GetAuthAPIKey(c *gin.Context) (appconfig.APIKeyConfig, bool) {
	if c == nil {
		return appconfig.APIKeyConfig{}, false
	}
	v, exists := c.Get(authAPIKeyContextKey)
	if !exists {
		return appconfig.APIKeyConfig{}, false
	}
	cfg, ok := v.(appconfig.APIKeyConfig)
	return cfg, ok
}
