package appconfig

import (
	"fmt"
	"gin_base/app/service/upstream"
	"reflect"
	"regexp"
	"strings"

	"github.com/mitchellh/mapstructure"
	"gopkg.in/yaml.v3"
)

var apiKeyNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// IsValidAPIKeyName 校验 API Key 标识名称格式（仅允许 [\w-_]）
func IsValidAPIKeyName(name string) bool {
	return apiKeyNamePattern.MatchString(name)
}

// APIKeyConfig 对外 API Key 配置（兼容纯字符串和对象两种 YAML 格式）
type APIKeyConfig struct {
	Key           string   `json:"key" yaml:"key" mapstructure:"key"`
	Name          string   `json:"name,omitempty" yaml:"name,omitempty" mapstructure:"name"`
	Enabled       *bool    `json:"enabled,omitempty" yaml:"enabled,omitempty" mapstructure:"enabled"`
	AllowedModels []string `json:"allowed_models,omitempty" yaml:"allowed_models,omitempty" mapstructure:"allowed_models"`
}

// IsEnabled 返回该密钥是否启用（未配置 enabled 时默认启用）
func (k APIKeyConfig) IsEnabled() bool {
	return k.Enabled == nil || *k.Enabled
}

// CanAccessModel 检查该密钥是否有权访问指定模型（AllowedModels 为空时允许所有模型）
func (k APIKeyConfig) CanAccessModel(model string) bool {
	if len(k.AllowedModels) == 0 {
		return true
	}
	for _, pattern := range k.AllowedModels {
		if pattern == "" {
			continue
		}
		if matchModelPattern(pattern, model) {
			return true
		}
	}
	return false
}

// Normalize 清理空白并去重 AllowedModels
func (k *APIKeyConfig) Normalize() {
	k.Key = strings.TrimSpace(k.Key)
	k.Name = strings.TrimSpace(k.Name)
	if len(k.AllowedModels) == 0 {
		k.AllowedModels = nil
		return
	}
	seen := make(map[string]struct{}, len(k.AllowedModels))
	cleaned := make([]string, 0, len(k.AllowedModels))
	for _, m := range k.AllowedModels {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if _, exists := seen[m]; exists {
			continue
		}
		seen[m] = struct{}{}
		cleaned = append(cleaned, m)
	}
	if len(cleaned) == 0 {
		k.AllowedModels = nil
	} else {
		k.AllowedModels = cleaned
	}
}

// UnmarshalYAML 支持 api_keys 中混合纯字符串（旧格式）与对象（新格式）
func (k *APIKeyConfig) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		k.Key = strings.TrimSpace(raw)
		k.Name = ""
		k.Enabled = nil
		k.AllowedModels = nil
		return nil
	case yaml.MappingNode:
		type rawAPIKeyConfig APIKeyConfig
		var raw rawAPIKeyConfig
		if err := value.Decode(&raw); err != nil {
			return err
		}
		*k = APIKeyConfig(raw)
		k.Normalize()
		return nil
	default:
		return fmt.Errorf("unsupported api_keys item yaml kind: %d", value.Kind)
	}
}

// APIKeyDecodeHookFunc 为 viper/mapstructure 提供兼容旧字符串格式与环境变量的解码钩子
func APIKeyDecodeHookFunc() mapstructure.DecodeHookFunc {
	keyType := reflect.TypeOf(APIKeyConfig{})
	sliceType := reflect.TypeOf([]APIKeyConfig{})

	return func(f reflect.Type, t reflect.Type, data interface{}) (interface{}, error) {
		rawStr, ok := data.(string)
		if !ok {
			return data, nil
		}
		raw := strings.TrimSpace(rawStr)
		if t == keyType {
			return APIKeyConfig{Key: raw}, nil
		}
		if t == sliceType {
			if raw == "" {
				return []APIKeyConfig{}, nil
			}
			parts := strings.Split(raw, ",")
			res := make([]APIKeyConfig, 0, len(parts))
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if p != "" {
					res = append(res, APIKeyConfig{Key: p})
				}
			}
			return res, nil
		}
		return data, nil
	}
}

// matchModelPattern 匹配模型名称（支持精确匹配和 * 通配符，不把 / 当路径分隔符）
func matchModelPattern(pattern, target string) bool {
	if pattern == "*" || pattern == target {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false
	}

	parts := strings.Split(pattern, "*")
	// 检查前缀
	if !strings.HasPrefix(target, parts[0]) {
		return false
	}
	remaining := target[len(parts[0]):]

	// 检查后缀
	last := parts[len(parts)-1]
	if !strings.HasSuffix(remaining, last) {
		return false
	}
	remaining = remaining[:len(remaining)-len(last)]

	// 按顺序匹配中间段
	for _, mid := range parts[1 : len(parts)-1] {
		if mid == "" {
			continue
		}
		idx := strings.Index(remaining, mid)
		if idx < 0 {
			return false
		}
		remaining = remaining[idx+len(mid):]
	}
	return true
}

// OpenAIProxyConfig OpenAI 代理配置
type OpenAIProxyConfig struct {
	// 对外提供的 API Keys（客户端使用这些 key 访问本服务，支持配置允许访问的模型）
	APIKeys []APIKeyConfig `mapstructure:"api_keys" yaml:"api_keys"`

	// 管理后台登录密钥（独立于 api_keys，用于管理页面登录）
	AdminKey string `mapstructure:"admin_key" yaml:"admin_key"`

	// 上游供应商配置
	Providers []upstream.ProviderConfig `mapstructure:"providers" yaml:"providers"`

	// 请求重试配置
	MaxRetries int `mapstructure:"max_retries" yaml:"max_retries"` // 单次请求最大尝试次数（默认1，不重试；设置>1启用故障转移）

	// 供应商管理器配置
	MaxFailures           int     `mapstructure:"max_failures" yaml:"max_failures"`                       // 最大连续失败次数（超过后标记供应商不健康）
	RecoveryInterval      int     `mapstructure:"recovery_interval" yaml:"recovery_interval"`             // 恢复间隔（秒）
	RecoveryBackoffFactor float64 `mapstructure:"recovery_backoff_factor" yaml:"recovery_backoff_factor"` // 恢复检查退避倍数（默认2.0，设为1禁用退避）
	RecoveryMaxInterval   int     `mapstructure:"recovery_max_interval" yaml:"recovery_max_interval"`     // 恢复检查最大间隔（秒，默认3600）
	HealthCheckPeriod     int     `mapstructure:"health_check_period" yaml:"health_check_period"`         // 健康检查周期（秒）
}
