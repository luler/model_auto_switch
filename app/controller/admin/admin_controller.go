package admin

import (
	"bytes"
	"fmt"
	"gin_base/app/appconfig"
	"gin_base/app/helper/log_helper"
	"gin_base/app/helper/response_helper"
	"gin_base/app/service/upstream"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

// AdminController 管理后台控制器
type AdminController struct {
	manager          *upstream.Manager
	apiKeys          []string
	adminKey         string
	configPath       string
	maxRetries       int
	detailLogEnabled atomic.Bool // 运行时开关：是否打印接口请求/响应 JSON 详情（默认关）
	mu               sync.RWMutex
}

// NewAdminController 创建管理控制器
func NewAdminController(manager *upstream.Manager, apiKeys []string, adminKey string, maxRetries int) *AdminController {
	if maxRetries <= 0 {
		maxRetries = 1
	}
	return &AdminController{
		manager:    manager,
		apiKeys:    apiKeys,
		adminKey:   adminKey,
		configPath: filepath.Join("app", "appconfig", "openai_proxy.yaml"),
		maxRetries: maxRetries,
	}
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

// SetAPIKeys 设置 API Keys（用于热重载）
func (c *AdminController) SetAPIKeys(apiKeys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apiKeys = apiKeys
}

// GetAPIKeys 获取当前 API Keys
func (c *AdminController) GetAPIKeys() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKeys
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

// trimModelMappings 清理所有供应商模型映射名称两端的空白字符
func trimModelMappings(req *SaveConfigRequest) {
	for pIdx := range req.Providers {
		for mIdx := range req.Providers[pIdx].ModelMappings {
			mapping := &req.Providers[pIdx].ModelMappings[mIdx]
			mapping.Upstream = strings.TrimSpace(mapping.Upstream)
			mapping.Alias = strings.TrimSpace(mapping.Alias)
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

	return nil
}

// loadConfig 加载配置文件
func (c *AdminController) loadConfig() (*appconfig.OpenAIProxyConfig, error) {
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
	// 读取原文件内容
	data, err := os.ReadFile(c.configPath)
	if err != nil {
		return err
	}

	// 解析为 yaml.Node 以保留注释和格式
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}

	// root 是 Document 节点，其 Content[0] 是实际的 Map 节点
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return fmt.Errorf("invalid yaml structure")
	}

	mapNode := root.Content[0]
	if mapNode.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node")
	}

	// 序列化新的 providers
	var providersNode yaml.Node
	if err := providersNode.Encode(req.Providers); err != nil {
		return err
	}

	// 更新或添加配置项的辅助函数
	updateOrAddField := func(key string, value int) {
		for i := 0; i < len(mapNode.Content)-1; i += 2 {
			if mapNode.Content[i].Value == key {
				mapNode.Content[i+1].Value = fmt.Sprintf("%d", value)
				return
			}
		}
		// 未找到则添加
		mapNode.Content = append(mapNode.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprintf("%d", value)},
		)
	}

	updateOrAddFieldString := func(key string, value string) {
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

	// 在 map 中找到 providers 键并替换值
	found := false
	for i := 0; i < len(mapNode.Content)-1; i += 2 {
		keyNode := mapNode.Content[i]
		if keyNode.Value == "providers" {
			// 替换 providers 的值节点
			mapNode.Content[i+1] = &providersNode
			found = true
			break
		}
	}

	// 如果没找到 providers 键，添加到末尾
	if !found {
		keyNode := &yaml.Node{
			Kind:  yaml.ScalarNode,
			Value: "providers",
		}
		mapNode.Content = append(mapNode.Content, keyNode, &providersNode)
	}

	// 更新全局配置参数（如果提供了）
	if req.MaxRetries != nil {
		updateOrAddField("max_retries", *req.MaxRetries)
	}
	if req.MaxFailures != nil {
		updateOrAddField("max_failures", *req.MaxFailures)
	}
	if req.RecoveryInterval != nil {
		updateOrAddField("recovery_interval", *req.RecoveryInterval)
	}
	if req.RecoveryBackoffFactor != nil {
		updateOrAddFieldString("recovery_backoff_factor", strconv.FormatFloat(*req.RecoveryBackoffFactor, 'f', -1, 64))
	}
	if req.RecoveryMaxInterval != nil {
		updateOrAddField("recovery_max_interval", *req.RecoveryMaxInterval)
	}
	if req.HealthCheckPeriod != nil {
		updateOrAddField("health_check_period", *req.HealthCheckPeriod)
	}

	// 序列化回 yaml
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(&root); err != nil {
		return err
	}
	encoder.Close()

	return os.WriteFile(c.configPath, buf.Bytes(), 0644)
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

	// 停止旧的 Manager
	if oldManager != nil {
		oldManager.Stop()
	}

	return nil
}
