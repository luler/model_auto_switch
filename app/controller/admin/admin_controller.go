package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"gin_base/app/appconfig"
	"gin_base/app/helper/log_helper"
	"gin_base/app/helper/persist_helper"
	"gin_base/app/helper/response_helper"
	"gin_base/app/middleware"
	"gin_base/app/service/upstream"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

const defaultKeyUsagePersistPath = "runtime/api_key_usage.json"

// apiKeyUsageFile 秘钥最后使用时间持久化文件结构（仅存密钥哈希，避免泄露明文）
type apiKeyUsageFile struct {
	UpdatedAt string           `json:"updated_at"`
	Keys      map[string]int64 `json:"keys"`
}

// AdminController 管理后台控制器
type AdminController struct {
	manager          *upstream.Manager
	apiKeyMap        atomic.Pointer[map[string]middleware.APIKeyEntry] // 无锁只读索引快照，支持高并发热重载
	adminKey         string
	configPath       string
	flusher          *persist_helper.Flusher // 统一 10 秒周期持久化调度器（模型统计 + 秘钥使用时间等）
	keyUsageTask     *persist_helper.Task    // 秘钥使用时间脏标记任务
	maxRetries       int
	detailLogEnabled atomic.Bool // 运行时开关：是否打印接口请求/响应 JSON 详情（默认关）
	mu               sync.RWMutex
	fileMu           sync.RWMutex // 保护配置文件读写，避免并发保存冲突
	stopOnce         sync.Once
}

// NewAdminController 创建管理控制器并启动统一周期持久化调度器
func NewAdminController(manager *upstream.Manager, apiKeys []appconfig.APIKeyConfig, adminKey string, maxRetries int) *AdminController {
	if maxRetries <= 0 {
		maxRetries = 1
	}
	ctrl := &AdminController{
		manager:    manager,
		adminKey:   adminKey,
		configPath: filepath.Join("app", "appconfig", "openai_proxy.yaml"),
		flusher:    persist_helper.NewFlusher(persist_helper.DefaultFlushInterval),
		maxRetries: maxRetries,
	}
	// 统一注册到 10 秒周期持久化调度器，后续新增落盘项直接 Register 即可
	ctrl.keyUsageTask = ctrl.flusher.Register("api_key_usage", false, ctrl.saveKeyUsageToFile)
	ctrl.flusher.Register("model_stats", true, func() error {
		if mgr := ctrl.GetManager(); mgr != nil {
			return mgr.SaveStatsToFile()
		}
		return nil
	})

	ctrl.setAPIKeys(apiKeys, ctrl.loadKeyUsageFromFile())
	ctrl.flusher.Start()
	return ctrl
}

// Stop 优雅停止当前 Manager 与统一持久化调度器（执行全部已注册任务的最终兜底落盘）
func (c *AdminController) Stop() {
	c.stopOnce.Do(func() {
		if mgr := c.GetManager(); mgr != nil {
			mgr.Stop()
		}
		c.flusher.Stop()
	})
}

func hashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (c *AdminController) loadKeyUsageFromFile() map[string]int64 {
	var snapshot apiKeyUsageFile
	if _, err := persist_helper.LoadJSONFile(defaultKeyUsagePersistPath, &snapshot); err != nil {
		log_helper.Warning(fmt.Sprintf("💾 Load api key usage failed: %v", err))
		return nil
	}
	return snapshot.Keys
}

func (c *AdminController) saveKeyUsageToFile() error {
	keyMap := c.APIKeySnapshot()
	records := make(map[string]int64, len(keyMap))
	for rawKey, entry := range keyMap {
		if entry.LastUsed == nil {
			continue
		}
		if ts := entry.LastUsed.Load(); ts > 0 {
			records[hashAPIKey(rawKey)] = ts
		}
	}

	return persist_helper.SaveJSONFileAtomic(defaultKeyUsagePersistPath, apiKeyUsageFile{
		UpdatedAt: time.Now().Format(time.RFC3339),
		Keys:      records,
	})
}

// SetManager 设置 Manager（用于热重载）
func (c *AdminController) SetManager(manager *upstream.Manager) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.manager = manager
}

// GetManager 获取当前 Manager
func (c *AdminController) GetManager() *upstream.Manager {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.manager
}

// SetMaxRetries 设置最大重试次数（用于热重载）
func (c *AdminController) SetMaxRetries(maxRetries int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if maxRetries <= 0 {
		maxRetries = 1
	}
	c.maxRetries = maxRetries
}

// GetMaxRetries 获取当前最大重试次数
func (c *AdminController) GetMaxRetries() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.maxRetries
}

// SetAPIKeys 设置 API Keys（用于热重载，原子替换只读查找索引并保留已有密钥的最后使用时间）
func (c *AdminController) SetAPIKeys(apiKeys []appconfig.APIKeyConfig) {
	c.setAPIKeys(apiKeys, nil)
}

func (c *AdminController) setAPIKeys(apiKeys []appconfig.APIKeyConfig, initialUsage map[string]int64) {
	c.mu.Lock()
	oldMap := c.APIKeySnapshot()
	keyMap := make(map[string]middleware.APIKeyEntry, len(apiKeys))
	removed := false
	restoredCount := 0

	for _, k := range apiKeys {
		item := k
		if k.Enabled != nil {
			v := *k.Enabled
			item.Enabled = &v
		}
		item.Normalize() // 重新分配并去重 AllowedModels，保证索引内切片不可变
		if item.Key == "" {
			continue
		}

		// 复用已有密钥的原子时间戳指针，热重载期间不丢失并发写入
		var lastUsed *atomic.Int64
		if oldEntry, exists := oldMap[item.Key]; exists && oldEntry.LastUsed != nil {
			lastUsed = oldEntry.LastUsed
		} else {
			lastUsed = &atomic.Int64{}
			if len(initialUsage) > 0 {
				if ts, ok := initialUsage[hashAPIKey(item.Key)]; ok && ts > 0 {
					lastUsed.Store(ts)
					restoredCount++
				}
			}
		}

		keyMap[item.Key] = middleware.APIKeyEntry{
			Config:   item,
			LastUsed: lastUsed,
		}
	}

	for oldKey := range oldMap {
		if _, stillExists := keyMap[oldKey]; !stillExists {
			removed = true
			break
		}
	}
	// 启动恢复时若持久化文件中存在已从 YAML 移除的旧 key，同样标记清理
	if len(initialUsage) > restoredCount {
		removed = true
	}

	c.apiKeyMap.Store(&keyMap)
	c.mu.Unlock()

	if removed {
		c.MarkKeyUsageDirty()
	}
}

// APIKeySnapshot 无锁获取当前只读 API Key 索引快照（调用方不可修改）
func (c *AdminController) APIKeySnapshot() map[string]middleware.APIKeyEntry {
	if p := c.apiKeyMap.Load(); p != nil {
		return *p
	}
	return nil
}

// MarkKeyUsageDirty 标记秘钥使用时间有更新，等待统一调度器周期刷盘
func (c *AdminController) MarkKeyUsageDirty() {
	c.keyUsageTask.MarkDirty()
}

// SetAdminKey 设置管理密钥（用于热重载）
func (c *AdminController) SetAdminKey(adminKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.adminKey = adminKey
}

// GetAdminKey 获取当前管理密钥
func (c *AdminController) GetAdminKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.adminKey
}

// IsDetailLogEnabled 是否开启请求/响应 JSON 详情日志
func (c *AdminController) IsDetailLogEnabled() bool {
	return c.detailLogEnabled.Load()
}

// GetDetailLog 获取详情日志开关状态
func (c *AdminController) GetDetailLog(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}
	response_helper.Success(ctx, "获取成功", gin.H{
		"enabled": c.IsDetailLogEnabled(),
	})
}

// SetDetailLogRequest 设置详情日志开关请求
type SetDetailLogRequest struct {
	Enabled bool `json:"enabled"`
}

// SetDetailLog 设置详情日志开关
func (c *AdminController) SetDetailLog(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	var req SetDetailLogRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		response_helper.Fail(ctx, "参数错误")
		return
	}

	c.detailLogEnabled.Store(req.Enabled)
	if req.Enabled {
		log_helper.Info("📝 详情日志已开启（将打印接口请求/响应 JSON）")
	} else {
		log_helper.Info("📝 详情日志已关闭")
	}
	response_helper.Success(ctx, "设置成功", gin.H{
		"enabled": c.IsDetailLogEnabled(),
	})
}

// LoginRequest 登录请求
type LoginRequest struct {
	APIKey string `json:"api_key"`
}

// Login 登录验证
func (c *AdminController) Login(ctx *gin.Context) {
	var req LoginRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		response_helper.Fail(ctx, "参数错误")
		return
	}

	adminKey := c.GetAdminKey()
	if adminKey != "" && req.APIKey == adminKey {
		response_helper.Success(ctx, "登录成功")
		return
	}

	response_helper.Common(ctx, 401, "管理密钥无效")
}

// ValidateAPIKey 验证管理密钥（从 header 获取）
func (c *AdminController) ValidateAPIKey(apiKey string) bool {
	adminKey := c.GetAdminKey()
	return adminKey != "" && apiKey == adminKey
}

// ResetStats 清空成功失败统计
func (c *AdminController) ResetStats(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	manager := c.GetManager()
	if manager == nil {
		response_helper.Fail(ctx, "服务未初始化")
		return
	}

	manager.ResetStats()
	manager.SaveStatsToFile()
	response_helper.Success(ctx, "统计已清空")
}

// CheckHealthRequest 健康检查请求
type CheckHealthRequest struct {
	ProviderName  string `json:"provider_name"`
	UpstreamModel string `json:"upstream_model"`
}

// CheckHealth 立即执行健康检查
func (c *AdminController) CheckHealth(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	manager := c.GetManager()
	if manager == nil {
		response_helper.Fail(ctx, "服务未初始化")
		return
	}

	var req CheckHealthRequest
	// 允许空body（检查所有异常模型）
	_ = ctx.ShouldBindJSON(&req)

	results := manager.CheckHealthNow(req.ProviderName, req.UpstreamModel)
	response_helper.Success(ctx, "检查完成", results)
}

// GetHealth 获取健康状态
func (c *AdminController) GetHealth(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	manager := c.GetManager()
	if manager == nil {
		response_helper.Fail(ctx, "服务未初始化")
		return
	}

	stats := manager.GetStats()
	response_helper.Success(ctx, "获取成功", stats)
}

// APIKeyItemDTO 管理接口传输用的单个密钥结构
type APIKeyItemDTO struct {
	Key           string   `json:"key"`
	Name          string   `json:"name"`
	Enabled       bool     `json:"enabled"`
	AllowedModels []string `json:"allowed_models"`
	LastUsedAt    int64    `json:"last_used_at,omitempty"`
}

// APIKeysResponse 密钥配置响应
type APIKeysResponse struct {
	APIKeys         []APIKeyItemDTO `json:"api_keys"`
	AvailableModels []string        `json:"available_models"`
}

// SaveAPIKeysRequest 保存密钥配置请求
type SaveAPIKeysRequest struct {
	APIKeys []APIKeyItemDTO `json:"api_keys"`
}

// GetAPIKeysConfig 获取对外 API Keys 配置及当前可选模型列表
func (c *AdminController) GetAPIKeysConfig(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	config, err := c.loadConfig()
	if err != nil {
		response_helper.Fail(ctx, "读取配置失败: "+err.Error())
		return
	}

	keyMap := c.APIKeySnapshot()
	items := make([]APIKeyItemDTO, 0, len(config.APIKeys))
	for _, k := range config.APIKeys {
		k.Normalize()
		allowed := k.AllowedModels
		if allowed == nil {
			allowed = []string{}
		}
		var lastUsedAt int64
		if entry, exists := keyMap[k.Key]; exists && entry.LastUsed != nil {
			lastUsedAt = entry.LastUsed.Load()
		}
		items = append(items, APIKeyItemDTO{
			Key:           k.Key,
			Name:          k.Name,
			Enabled:       k.IsEnabled(),
			AllowedModels: allowed,
			LastUsedAt:    lastUsedAt,
		})
	}

	response_helper.Success(ctx, "获取成功", APIKeysResponse{
		APIKeys:         items,
		AvailableModels: collectAvailableModels(config.Providers),
	})
}

// SaveAPIKeysConfig 保存对外 API Keys 配置并立即热重载生效
func (c *AdminController) SaveAPIKeysConfig(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	var req SaveAPIKeysRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		response_helper.Fail(ctx, "参数错误: "+err.Error())
		return
	}

	apiKeys, err := parseAndValidateAPIKeys(req.APIKeys)
	if err != nil {
		response_helper.Fail(ctx, err.Error())
		return
	}

	if err := c.saveAPIKeys(apiKeys); err != nil {
		response_helper.Fail(ctx, "保存密钥配置失败: "+err.Error())
		return
	}

	// 热重载内存中的 API Key 鉴权表
	c.SetAPIKeys(apiKeys)

	log_helper.Info(fmt.Sprintf("🔑 密钥配置已更新并热重载（共 %d 个密钥）", len(apiKeys)))
	response_helper.Success(ctx, "保存成功")
}

// collectAvailableModels 从供应商配置中收集去重并排序后的所有模型别名
func collectAvailableModels(providers []upstream.ProviderConfig) []string {
	modelSet := make(map[string]struct{})
	for _, p := range providers {
		for _, mm := range p.ModelMappings {
			alias := strings.TrimSpace(mm.Alias)
			if alias == "" {
				alias = strings.TrimSpace(mm.Upstream)
			}
			if alias != "" {
				modelSet[alias] = struct{}{}
			}
		}
	}
	models := make([]string, 0, len(modelSet))
	for m := range modelSet {
		models = append(models, m)
	}
	sort.Strings(models)
	return models
}

// parseAndValidateAPIKeys 清洗并校验提交的密钥配置列表
func parseAndValidateAPIKeys(items []APIKeyItemDTO) ([]appconfig.APIKeyConfig, error) {
	seenKeys := make(map[string]int, len(items))
	seenNames := make(map[string]int, len(items))
	result := make([]appconfig.APIKeyConfig, 0, len(items))

	for i, item := range items {
		cfg := appconfig.APIKeyConfig{
			Key:           item.Key,
			Name:          item.Name,
			AllowedModels: item.AllowedModels,
		}
		if !item.Enabled {
			disabled := false
			cfg.Enabled = &disabled
		}
		cfg.Normalize()

		if cfg.Name == "" {
			return nil, fmt.Errorf("第 %d 个密钥的标识名称不能为空", i+1)
		}
		if !appconfig.IsValidAPIKeyName(cfg.Name) {
			return nil, fmt.Errorf("第 %d 个密钥的标识名称「%s」格式无效，仅允许字母、数字、下划线(_)和连字符(-)", i+1, cfg.Name)
		}
		if prevIdx, exists := seenNames[cfg.Name]; exists {
			return nil, fmt.Errorf("第 %d 个密钥的标识名称「%s」与第 %d 个密钥重复，请检查", i+1, cfg.Name, prevIdx+1)
		}
		if cfg.Key == "" {
			return nil, fmt.Errorf("第 %d 个密钥不能为空", i+1)
		}
		if prevIdx, exists := seenKeys[cfg.Key]; exists {
			return nil, fmt.Errorf("第 %d 个密钥与第 %d 个密钥重复，请检查", i+1, prevIdx+1)
		}
		seenNames[cfg.Name] = i
		seenKeys[cfg.Key] = i
		result = append(result, cfg)
	}

	return result, nil
}

// updateConfigYAML 读取配置文件为 yaml.Node，执行局部修改后写回，保留注释和未修改字段
func (c *AdminController) updateConfigYAML(mutate func(mapNode *yaml.Node) error) error {
	c.fileMu.Lock()
	defer c.fileMu.Unlock()

	data, err := os.ReadFile(c.configPath)
	if err != nil {
		return err
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}

	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return fmt.Errorf("invalid yaml structure")
	}

	mapNode := root.Content[0]
	if mapNode.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node")
	}

	if err := mutate(mapNode); err != nil {
		return err
	}

	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(&root); err != nil {
		_ = encoder.Close()
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}

	return os.WriteFile(c.configPath, buf.Bytes(), 0644)
}

// saveAPIKeys 仅更新配置文件中的 api_keys 字段，保留其余配置和注释
func (c *AdminController) saveAPIKeys(apiKeys []appconfig.APIKeyConfig) error {
	return c.updateConfigYAML(func(mapNode *yaml.Node) error {
		encodeKeys := apiKeys
		if encodeKeys == nil {
			encodeKeys = []appconfig.APIKeyConfig{}
		}

		var apiKeysNode yaml.Node
		if err := apiKeysNode.Encode(encodeKeys); err != nil {
			return err
		}

		for i := 0; i < len(mapNode.Content)-1; i += 2 {
			if mapNode.Content[i].Value == "api_keys" {
				oldVal := mapNode.Content[i+1]
				apiKeysNode.HeadComment = oldVal.HeadComment
				apiKeysNode.LineComment = oldVal.LineComment
				apiKeysNode.FootComment = oldVal.FootComment
				mapNode.Content[i+1] = &apiKeysNode
				return nil
			}
		}

		mapNode.Content = append(mapNode.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "api_keys"},
			&apiKeysNode,
		)
		return nil
	})
}

// ConfigResponse 配置响应
type ConfigResponse struct {
	Providers             []upstream.ProviderConfig `json:"providers"`
	MaxRetries            int                       `json:"max_retries"`
	MaxFailures           int                       `json:"max_failures"`
	RecoveryInterval      int                       `json:"recovery_interval"`
	RecoveryBackoffFactor float64                   `json:"recovery_backoff_factor"`
	RecoveryMaxInterval   int                       `json:"recovery_max_interval"`
	HealthCheckPeriod     int                       `json:"health_check_period"`
}

// GetConfig 获取配置
func (c *AdminController) GetConfig(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	// 读取配置文件
	config, err := c.loadConfig()
	if err != nil {
		response_helper.Fail(ctx, "读取配置失败: "+err.Error())
		return
	}

	response_helper.Success(ctx, "获取成功", ConfigResponse{
		Providers:             config.Providers,
		MaxRetries:            config.MaxRetries,
		MaxFailures:           config.MaxFailures,
		RecoveryInterval:      config.RecoveryInterval,
		RecoveryBackoffFactor: config.RecoveryBackoffFactor,
		RecoveryMaxInterval:   config.RecoveryMaxInterval,
		HealthCheckPeriod:     config.HealthCheckPeriod,
	})
}

// SaveConfigRequest 保存配置请求
type SaveConfigRequest struct {
	Providers             []upstream.ProviderConfig `json:"providers"`
	MaxRetries            *int                      `json:"max_retries,omitempty"`
	MaxFailures           *int                      `json:"max_failures,omitempty"`
	RecoveryInterval      *int                      `json:"recovery_interval,omitempty"`
	RecoveryBackoffFactor *float64                  `json:"recovery_backoff_factor,omitempty"`
	RecoveryMaxInterval   *int                      `json:"recovery_max_interval,omitempty"`
	HealthCheckPeriod     *int                      `json:"health_check_period,omitempty"`
}

// SaveConfig 保存配置
func (c *AdminController) SaveConfig(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	var req SaveConfigRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		response_helper.Fail(ctx, "参数错误: "+err.Error())
		return
	}

	trimModelMappings(&req)

	if err := validateSaveConfigRequest(&req); err != nil {
		response_helper.Fail(ctx, err.Error())
		return
	}

	// 保存配置到文件（更新 providers 和全局配置）
	if err := c.saveConfig(&req); err != nil {
		response_helper.Fail(ctx, "保存配置失败: "+err.Error())
		return
	}

	// 读取完整配置用于热重载
	config, err := c.loadConfig()
	if err != nil {
		response_helper.Fail(ctx, "读取配置失败: "+err.Error())
		return
	}

	// 热重载 Manager
	if err := c.reloadManager(config); err != nil {
		response_helper.Fail(ctx, "重载配置失败: "+err.Error())
		return
	}

	log_helper.Info("⚙️ 配置已更新并重载")
	response_helper.Success(ctx, "保存成功")
}

// trimModelMappings 清理所有供应商模型映射名称两端的空白字符及特性去重
func trimModelMappings(req *SaveConfigRequest) {
	for pIdx := range req.Providers {
		for mIdx := range req.Providers[pIdx].ModelMappings {
			mapping := &req.Providers[pIdx].ModelMappings[mIdx]
			mapping.Upstream = strings.TrimSpace(mapping.Upstream)
			mapping.Alias = strings.TrimSpace(mapping.Alias)
			mapping.Features = upstream.NormalizeFeatures(mapping.Features)
		}
	}
}

func validateSaveConfigRequest(req *SaveConfigRequest) error {
	if req.MaxRetries != nil && *req.MaxRetries < 1 {
		return fmt.Errorf("单次请求最大尝试次数必须大于等于 1")
	}
	if req.MaxFailures != nil && *req.MaxFailures < 1 {
		return fmt.Errorf("连续失败标记不健康次数必须大于等于 1")
	}
	if req.RecoveryInterval != nil && *req.RecoveryInterval < 1 {
		return fmt.Errorf("恢复检查间隔必须大于等于 1 秒")
	}
	if req.RecoveryBackoffFactor != nil && *req.RecoveryBackoffFactor < 1 {
		return fmt.Errorf("恢复检查退避倍数必须大于等于 1")
	}
	if req.RecoveryMaxInterval != nil && *req.RecoveryMaxInterval < 1 {
		return fmt.Errorf("恢复检查最大间隔必须大于等于 1 秒")
	}
	if req.HealthCheckPeriod != nil && *req.HealthCheckPeriod < 1 {
		return fmt.Errorf("健康检查周期必须大于等于 1 秒")
	}

	for pIdx, provider := range req.Providers {
		providerLabel := strings.TrimSpace(provider.Name)
		if providerLabel == "" {
			providerLabel = fmt.Sprintf("第 %d 个供应商", pIdx+1)
		} else {
			providerLabel = fmt.Sprintf("供应商 %s", providerLabel)
		}
		if strings.TrimSpace(provider.Name) == "" {
			return fmt.Errorf("第 %d 个供应商名称不能为空", pIdx+1)
		}
		if strings.TrimSpace(provider.BaseURL) == "" {
			return fmt.Errorf("%s 的 Base URL 不能为空", providerLabel)
		}
		if strings.TrimSpace(provider.APIKey) == "" {
			return fmt.Errorf("%s 的 API Key 不能为空", providerLabel)
		}
		if provider.Weight < 1 {
			return fmt.Errorf("%s 的权重必须大于等于 1", providerLabel)
		}
		if provider.Timeout < 1 {
			return fmt.Errorf("%s 的超时时间必须大于等于 1 秒", providerLabel)
		}
		for mIdx, mapping := range provider.ModelMappings {
			if strings.TrimSpace(mapping.Upstream) == "" {
				return fmt.Errorf("%s 的第 %d 行模型映射：上游模型名不能为空", providerLabel, mIdx+1)
			}
			if mapping.Weight < 1 {
				return fmt.Errorf("%s 的第 %d 行模型映射：权重必须大于等于 1", providerLabel, mIdx+1)
			}
			if mapping.Timeout < 0 {
				return fmt.Errorf("%s 的第 %d 行模型映射：超时时间不能小于 0", providerLabel, mIdx+1)
			}
		}
	}

	if err := upstream.ValidateProviderConfigs(req.Providers); err != nil {
		return err
	}

	return nil
}

// loadConfig 加载配置文件
func (c *AdminController) loadConfig() (*appconfig.OpenAIProxyConfig, error) {
	c.fileMu.RLock()
	defer c.fileMu.RUnlock()

	data, err := os.ReadFile(c.configPath)
	if err != nil {
		return nil, err
	}

	var config appconfig.OpenAIProxyConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}

	return &config, nil
}

// saveConfig 保存配置到文件（更新 providers 和全局配置，保留其他字段和注释）
func (c *AdminController) saveConfig(req *SaveConfigRequest) error {
	return c.updateConfigYAML(func(mapNode *yaml.Node) error {
		var providersNode yaml.Node
		if err := providersNode.Encode(req.Providers); err != nil {
			return err
		}

		updateOrAddFieldString := func(key, value string) {
			for i := 0; i < len(mapNode.Content)-1; i += 2 {
				if mapNode.Content[i].Value == key {
					mapNode.Content[i+1].Value = value
					return
				}
			}
			mapNode.Content = append(mapNode.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: key},
				&yaml.Node{Kind: yaml.ScalarNode, Value: value},
			)
		}

		found := false
		for i := 0; i < len(mapNode.Content)-1; i += 2 {
			if mapNode.Content[i].Value == "providers" {
				mapNode.Content[i+1] = &providersNode
				found = true
				break
			}
		}
		if !found {
			mapNode.Content = append(mapNode.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: "providers"},
				&providersNode,
			)
		}

		if req.MaxRetries != nil {
			updateOrAddFieldString("max_retries", strconv.Itoa(*req.MaxRetries))
		}
		if req.MaxFailures != nil {
			updateOrAddFieldString("max_failures", strconv.Itoa(*req.MaxFailures))
		}
		if req.RecoveryInterval != nil {
			updateOrAddFieldString("recovery_interval", strconv.Itoa(*req.RecoveryInterval))
		}
		if req.RecoveryBackoffFactor != nil {
			updateOrAddFieldString("recovery_backoff_factor", strconv.FormatFloat(*req.RecoveryBackoffFactor, 'f', -1, 64))
		}
		if req.RecoveryMaxInterval != nil {
			updateOrAddFieldString("recovery_max_interval", strconv.Itoa(*req.RecoveryMaxInterval))
		}
		if req.HealthCheckPeriod != nil {
			updateOrAddFieldString("health_check_period", strconv.Itoa(*req.HealthCheckPeriod))
		}
		return nil
	})
}

// GetLogs 获取最新日志
func (c *AdminController) GetLogs(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	logPath := filepath.Join("runtime", "logs", "app.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		response_helper.Fail(ctx, "读取日志失败: "+err.Error())
		return
	}

	// 获取最新200行
	lines := bytes.Split(data, []byte("\n"))
	start := 0
	if len(lines) > 200 {
		start = len(lines) - 200
	}
	recentLines := lines[start:]

	response_helper.Success(ctx, "获取成功", gin.H{
		"logs": string(bytes.Join(recentLines, []byte("\n"))),
	})
}

// ClearLogs 清空日志文件
func (c *AdminController) ClearLogs(ctx *gin.Context) {
	apiKey := ctx.GetHeader("X-API-Key")
	if !c.ValidateAPIKey(apiKey) {
		response_helper.Common(ctx, 401, "未授权")
		return
	}

	logPath := filepath.Join("runtime", "logs", "app.log")
	if err := os.WriteFile(logPath, []byte{}, 0644); err != nil {
		response_helper.Fail(ctx, "清空日志失败: "+err.Error())
		return
	}

	log_helper.Info("⚙️ 日志文件已清空")
	response_helper.Success(ctx, "清空成功")
}

// reloadManager 重载 Manager
func (c *AdminController) reloadManager(config *appconfig.OpenAIProxyConfig) error {
	oldManager := c.GetManager()

	// 保存旧的轮询计数器值、模型统计和健康状态（统计快照已含健康状态）
	var oldCounter uint64
	var oldSnapshot upstream.StatsSnapshotFile
	if oldManager != nil {
		oldCounter = oldManager.GetRoundRobinCounter()
		oldSnapshot = oldManager.ExportStatsSnapshot()
	}

	// 创建新的管理器配置
	recoveryInterval := 30
	healthCheckPeriod := 60
	maxFailures := 3
	recoveryBackoffFactor := 2.0
	recoveryMaxInterval := 3600

	if config.RecoveryInterval > 0 {
		recoveryInterval = config.RecoveryInterval
	}
	if config.HealthCheckPeriod > 0 {
		healthCheckPeriod = config.HealthCheckPeriod
	}
	if config.MaxFailures > 0 {
		maxFailures = config.MaxFailures
	}
	if config.RecoveryBackoffFactor > 0 {
		recoveryBackoffFactor = config.RecoveryBackoffFactor
	}
	if config.RecoveryMaxInterval > 0 {
		recoveryMaxInterval = config.RecoveryMaxInterval
	}

	mgrConfig := upstream.ManagerConfig{
		MaxFailures:           maxFailures,
		RecoveryInterval:      time.Duration(recoveryInterval) * time.Second,
		RecoveryBackoffFactor: recoveryBackoffFactor,
		RecoveryMaxInterval:   time.Duration(recoveryMaxInterval) * time.Second,
		HealthCheckPeriod:     time.Duration(healthCheckPeriod) * time.Second,
	}

	// 创建新的 Manager
	newManager := upstream.NewManager(config.Providers, mgrConfig)

	// 恢复轮询计数器值、模型统计和健康状态（统计快照已含健康状态，保持负载均衡状态和运行时状态）
	if oldManager != nil {
		newManager.SetRoundRobinCounter(oldCounter)
		newManager.ImportStatsSnapshot(oldSnapshot)
	}
	newManager.StartBackgroundWorkers()

	// 更新 Manager
	c.SetManager(newManager)

	// 更新 MaxRetries
	if config.MaxRetries > 0 {
		c.SetMaxRetries(config.MaxRetries)
	}

	// 更新 AdminKey
	if config.AdminKey != "" {
		c.SetAdminKey(config.AdminKey)
	}

	// 同步最新 APIKeys
	c.SetAPIKeys(config.APIKeys)

	// 停止旧的 Manager
	if oldManager != nil {
		oldManager.Stop()
	}

	return nil
}
