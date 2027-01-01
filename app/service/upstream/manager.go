package upstream

import (
	"bytes"
	"context"
	"fmt"
	"gin_base/app/helper/log_helper"
	"gin_base/app/helper/persist_helper"
	"io"
	"math"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BaseUpstreamModel 忽略第一个 # 及其后的任意字符，提取真实上游模型基名（如 "deepseek:free#aaa" -> "deepseek:free"）。
// 不含 # 时原样返回。
func BaseUpstreamModel(upstreamModel string) string {
	if idx := strings.IndexByte(upstreamModel, '#'); idx > 0 {
		return upstreamModel[:idx]
	}
	return upstreamModel
}

// ValidateProviderConfigs 校验供应商名称/endpoint 一致性与同供应商内条目唯一性
func ValidateProviderConfigs(providers []ProviderConfig) error {
	providerEndpoints := make(map[string]string, len(providers))
	for _, p := range providers {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		endpoint := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
		if prevEndpoint, exists := providerEndpoints[name]; exists {
			if prevEndpoint != endpoint {
				return fmt.Errorf("供应商 %s 存在重复定义且 endpoint 不一致（%s vs %s）", name, prevEndpoint, endpoint)
			}
			return fmt.Errorf("供应商 %s 名称重复，请合并配置", name)
		}
		providerEndpoints[name] = endpoint

		seenEntries := make(map[string]int, len(p.ModelMappings))
		for mIdx, mm := range p.ModelMappings {
			rawUpstream := strings.TrimSpace(mm.Upstream)
			if rawUpstream == "" {
				continue
			}
			if strings.HasPrefix(rawUpstream, "#") {
				return fmt.Errorf("供应商 %s 第 %d 行模型映射的上游模型名无效（%s）：# 前的基名不能为空", name, mIdx+1, rawUpstream)
			}
			effectiveAlias := strings.TrimSpace(mm.Alias)
			if effectiveAlias == "" {
				effectiveAlias = rawUpstream
			}
			entryKey := statsKey(effectiveAlias, rawUpstream)
			if prevIdx, exists := seenEntries[entryKey]; exists {
				base := BaseUpstreamModel(rawUpstream)
				return fmt.Errorf("供应商 %s 第 %d 行与第 %d 行模型映射重复（别名 %s -> 上游 %s），同上游多条目请使用 #后缀 区分（如 %s#r1）",
					name, prevIdx+1, mIdx+1, effectiveAlias, rawUpstream, base)
			}
			seenEntries[entryKey] = mIdx
		}
	}
	return nil
}

// 模型特性常量
const (
	FeatureNoImage = "no_image" // 不支持图片输入
)

// ModelMapping 模型映射配置
type ModelMapping struct {
	Alias       string   `json:"alias" yaml:"alias" mapstructure:"alias"`                                          // 对外暴露的别名（可选，不填则等于 upstream）
	Upstream    string   `json:"upstream" yaml:"upstream" mapstructure:"upstream"`                                 // 上游实际模型名（必填）
	Priority    int      `json:"priority" yaml:"priority" mapstructure:"priority"`                                 // 优先级（数值越小优先级越高，默认0）
	Weight      int      `json:"weight" yaml:"weight" mapstructure:"weight"`                                       // 负载均衡权重（默认1）
	Timeout     int      `json:"timeout" yaml:"timeout" mapstructure:"timeout"`                                    // 单模型超时时间（秒，<=0表示使用供应商配置）
	Features    []string `json:"features,omitempty" yaml:"features,omitempty" mapstructure:"features"`             // 模型特性（如 no_image）
	MaxFailures *int     `json:"max_failures,omitempty" yaml:"max_failures,omitempty" mapstructure:"max_failures"` // 该模型的连续失败阈值（可选，不填则使用全局配置）
}

// NormalizeFeatures 清理特性列表中的空白项并去重
func NormalizeFeatures(features []string) []string {
	if len(features) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(features))
	cleaned := make([]string, 0, len(features))
	for _, f := range features {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if _, exists := seen[f]; exists {
			continue
		}
		seen[f] = struct{}{}
		cleaned = append(cleaned, f)
	}
	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}

// HasFeature 检查模型映射是否包含指定特性
func (mm *ModelMapping) HasFeature(feature string) bool {
	for _, f := range mm.Features {
		if f == feature {
			return true
		}
	}
	return false
}

// ProviderConfig 上游供应商配置
type ProviderConfig struct {
	Name          string         `json:"name" yaml:"name" mapstructure:"name"`                               // 供应商名称
	BaseURL       string         `json:"base_url" yaml:"base_url" mapstructure:"base_url"`                   // 基础URL
	APIKey        string         `json:"api_key" yaml:"api_key" mapstructure:"api_key"`                      // API Key
	Weight        int            `json:"weight" yaml:"weight" mapstructure:"weight"`                         // 负载均衡权重（默认1）
	Priority      int            `json:"priority" yaml:"priority" mapstructure:"priority"`                   // 优先级（数值越小优先级越高，默认0）
	Timeout       int            `json:"timeout" yaml:"timeout" mapstructure:"timeout"`                      // 超时时间（秒）
	ModelMappings []ModelMapping `json:"model_mappings" yaml:"model_mappings" mapstructure:"model_mappings"` // 模型映射
	ExcludeParams []string       `json:"exclude_params" yaml:"exclude_params" mapstructure:"exclude_params"` // 要过滤的参数列表
}

// ProviderModel 供应商+模型组合（用于路由）
type ProviderModel struct {
	Provider *Provider
	Mapping  ModelMapping
}

// ModelHealth 模型健康状态（按供应商 + 上游基名共享）
type ModelHealth struct {
	Healthy          atomic.Bool  // 是否健康
	LastFailure      atomic.Int64 // 上次失败时间戳(秒)
	LastCheckTime    atomic.Int64 // 上次健康检查时间戳(纳秒)
	RecoveryAttempts atomic.Int32 // 连续恢复探测失败次数（用于退避计算）
	UnhealthySince   atomic.Int64 // 开始异常的时间戳(秒)，健康时为0
	lastFailurePath  atomic.Value // 上次失败的接口路径（用于恢复探测）
	recoverMutex     sync.Mutex   // 恢复检查互斥锁，防止并发重复检查
}

// ModelStats 模型统计数据（按 alias+完整条目名 独立存储，连续失败计数同样条目独立）
type ModelStats struct {
	TodaySuccess        atomic.Int64 // 今日成功请求数
	TodayFailure        atomic.Int64 // 今日失败请求数
	TotalSuccess        atomic.Int64 // 总成功请求数
	TotalFailure        atomic.Int64 // 总失败请求数
	ConsecutiveFailures atomic.Int32 // 该条目的连续失败次数（独立计数，达阈值后联动标记同基名异常）
	maxFailures         int          // 该条目的连续失败阈值
}

// ModelStatsSnapshot 模型统计快照（含健康状态，统一落盘）
type ModelStatsSnapshot struct {
	ProviderName     string `json:"provider_name"`
	ModelAlias       string `json:"model_alias"`
	UpstreamModel    string `json:"upstream_model"`
	TodaySuccess     int64  `json:"today_success"`
	TodayFailure     int64  `json:"today_failure"`
	TotalSuccess     int64  `json:"total_success"`
	TotalFailure     int64  `json:"total_failure"`
	Healthy          bool   `json:"healthy"`           // 健康状态
	UnhealthySince   int64  `json:"unhealthy_since"`   // 开始异常的时间戳(秒)，健康时为0
	RecoveryAttempts int32  `json:"recovery_attempts"` // 连续恢复探测失败次数（用于退避计算），重载后保持退避节奏
	LastCheckTime    int64  `json:"last_check_time"`   // 上次健康检查时间戳(纳秒)，重载后避免立即重复检查
}

// StatsSnapshotFile 模型统计持久化文件（统计 + 健康状态合并落盘）
type StatsSnapshotFile struct {
	Date    string               `json:"date"`
	SavedAt string               `json:"saved_at"`
	Models  []ModelStatsSnapshot `json:"models"`
}

// Provider 上游供应商
type Provider struct {
	Config       ProviderConfig
	totalReqs    atomic.Int64            // 总请求数
	successReqs  atomic.Int64            // 成功请求数
	mu           sync.RWMutex            // 保护其他字段
	httpClient   *http.Client            // HTTP 客户端（非流式请求）
	streamClient *http.Client            // HTTP 客户端（流式请求，无超时）
	modelIndex   map[string][]int        // alias -> ModelMappings 索引
	modelHealths map[string]*ModelHealth // upstream -> ModelHealth (健康状态)
	modelStats   map[string]*ModelStats  // "alias|upstream" -> ModelStats (统计数据)
}

const (
	defaultStatsPersistPath = "runtime/model_stats.json"
	statsDateLayout         = "2006-01-02"
)

// ProviderModelHealth 供应商模型健康信息
type ProviderModelHealth struct {
	ProviderName      string   `json:"provider_name"`
	ModelAlias        string   `json:"model_alias"`    // 模型别名
	UpstreamModel     string   `json:"upstream_model"` // 上游模型名
	Healthy           bool     `json:"healthy"`
	UnhealthySince    int64    `json:"unhealthy_since"`     // 开始异常的时间戳(秒)，健康时为0
	TodayFailureCount int32    `json:"today_failure_count"` // 今日失败请求数
	FailureCount      int32    `json:"failure_count"`
	TodaySuccessReqs  int64    `json:"today_success_requests"` // 今日成功请求数
	TodayTotalReqs    int64    `json:"today_total_requests"`   // 今日总请求数
	TodaySuccessRate  float64  `json:"today_success_rate"`     // 今日成功率(%)
	TotalReqs         int64    `json:"total_requests"`         // 总请求数
	SuccessReqs       int64    `json:"success_requests"`       // 成功请求数
	SuccessRate       float64  `json:"success_rate"`           // 成功率(%)
	Priority          int      `json:"priority"`               // 模型优先级
	ProviderPriority  int      `json:"provider_priority"`      // 供应商优先级
	Weight            int      `json:"weight"`                 // 模型权重
	ProviderWeight    int      `json:"provider_weight"`        // 供应商权重
	Timeout           int      `json:"timeout"`                // 超时时间（秒）
	Features          []string `json:"features,omitempty"`     // 模型特性
}

// ProviderStats 供应商统计信息
type ProviderStats struct {
	Name         string                `json:"name"`
	Healthy      bool                  `json:"healthy"`
	FailureCount int32                 `json:"failure_count"`
	TotalReqs    int64                 `json:"total_requests"`
	SuccessReqs  int64                 `json:"success_requests"`
	SuccessRate  float64               `json:"success_rate"`
	ModelHealths []ProviderModelHealth `json:"model_healths"`
}

// Manager 供应商管理器
type Manager struct {
	providers         []*Provider
	mu                sync.RWMutex
	roundRobinCounter atomic.Uint64
	tieBreakCounter   atomic.Uint64

	// 配置
	maxFailures           int           // 最大连续失败次数，超过后标记为不健康
	recoveryInterval      time.Duration // 恢复检查间隔
	recoveryBackoffFactor float64       // 恢复检查退避倍数
	recoveryMaxInterval   time.Duration // 恢复检查最大间隔
	healthCheckPeriod     time.Duration // 健康检查周期
	statsPersistPath      string        // 模型统计持久化文件路径
	currentStatsDate      atomic.Value  // 当前统计日期（YYYY-MM-DD）
	dailyStatsMu          sync.RWMutex

	// 停止信号
	stopChan  chan struct{}
	stopOnce  sync.Once
	startOnce sync.Once
	workerWg  sync.WaitGroup
	saveMutex sync.Mutex
}

// ManagerConfig 管理器配置
type ManagerConfig struct {
	MaxFailures           int           // 最大连续失败次数
	RecoveryInterval      time.Duration // 恢复间隔
	RecoveryBackoffFactor float64       // 恢复检查退避倍数
	RecoveryMaxInterval   time.Duration // 恢复检查最大间隔
	HealthCheckPeriod     time.Duration // 健康检查周期
}

// NewManager 创建供应商管理器
func NewManager(configs []ProviderConfig, mgrConfig ManagerConfig) *Manager {
	m := &Manager{
		providers:             make([]*Provider, 0, len(configs)),
		maxFailures:           mgrConfig.MaxFailures,
		recoveryInterval:      mgrConfig.RecoveryInterval,
		recoveryBackoffFactor: mgrConfig.RecoveryBackoffFactor,
		recoveryMaxInterval:   mgrConfig.RecoveryMaxInterval,
		healthCheckPeriod:     mgrConfig.HealthCheckPeriod,
		statsPersistPath:      defaultStatsPersistPath,
		stopChan:              make(chan struct{}),
	}
	m.currentStatsDate.Store(currentStatsDate())

	for _, cfg := range configs {
		if cfg.Timeout <= 0 {
			cfg.Timeout = 60
		}
		// 处理 Provider 级别的默认值
		if cfg.Weight <= 0 {
			cfg.Weight = 1
		}

		// 处理 ModelMappings 默认值
		for i := range cfg.ModelMappings {
			if cfg.ModelMappings[i].Alias == "" {
				cfg.ModelMappings[i].Alias = cfg.ModelMappings[i].Upstream
			}
			if cfg.ModelMappings[i].Weight <= 0 {
				cfg.ModelMappings[i].Weight = 1
			}
			if cfg.ModelMappings[i].Timeout < 0 {
				cfg.ModelMappings[i].Timeout = 0
			}
			cfg.ModelMappings[i].Features = NormalizeFeatures(cfg.ModelMappings[i].Features)
		}

		// 创建优化的 Transport 配置
		transport := &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:        500,
			MaxIdleConnsPerHost: 100,
			MaxConnsPerHost:     200,
			IdleConnTimeout:     90 * time.Second,
		}

		p := &Provider{
			Config: cfg,
			httpClient: &http.Client{
				// 请求超时由每次请求的上下文控制（支持模型级别超时独立配置）
				Transport: transport,
			},
			streamClient: &http.Client{
				// 流式请求不设置超时，由上下文控制
				Transport: transport,
			},
			modelIndex:   make(map[string][]int),
			modelHealths: make(map[string]*ModelHealth),
			modelStats:   make(map[string]*ModelStats),
		}

		// 构建模型索引和初始化模型健康状态、统计数据
		for i, mm := range cfg.ModelMappings {
			p.modelIndex[mm.Alias] = append(p.modelIndex[mm.Alias], i)

			// 初始化该上游基名的健康状态（同一供应商内同基名条目共享健康/异常/冷却/恢复状态）
			baseUpstream := BaseUpstreamModel(mm.Upstream)
			if _, exists := p.modelHealths[baseUpstream]; !exists {
				health := &ModelHealth{}
				health.Healthy.Store(true)
				health.LastCheckTime.Store(0) // 初始化为0，确保第一次检查可以触发
				// 确保每个ModelHealth都有独立的mutex
				p.modelHealths[baseUpstream] = health
			}

			// 初始化该 alias+完整条目名 组合的条目级统计与独立连续失败计数
			entryMaxFailures := m.maxFailures
			if mm.MaxFailures != nil && *mm.MaxFailures > 0 {
				entryMaxFailures = *mm.MaxFailures
			}
			statsKey := statsKey(mm.Alias, mm.Upstream)
			if _, exists := p.modelStats[statsKey]; !exists {
				p.modelStats[statsKey] = &ModelStats{
					maxFailures: entryMaxFailures,
				}
			}
		}

		m.providers = append(m.providers, p)
	}

	// 启动后台健康检查
	m.StartBackgroundWorkers()

	return m
}

// GetUpstreamModel 获取上游模型名（根据别名和映射索引）
func (p *Provider) GetUpstreamModel(alias string, mappingIdx int) string {
	if mappingIdx >= 0 && mappingIdx < len(p.Config.ModelMappings) {
		return p.Config.ModelMappings[mappingIdx].Upstream
	}
	return alias
}

// GetModelMapping 获取模型映射
func (p *Provider) GetModelMapping(alias string, mappingIdx int) *ModelMapping {
	if mappingIdx >= 0 && mappingIdx < len(p.Config.ModelMappings) {
		return &p.Config.ModelMappings[mappingIdx]
	}
	return nil
}

// GetModelTimeout 获取指定上游模型（或基名）的有效超时时间
// 如果模型单独配置了 timeout > 0 则使用模型配置（优先精确匹配，其次匹配同基名条目），否则回退到供应商默认超时时间
func (p *Provider) GetModelTimeout(upstreamModel string) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	base := BaseUpstreamModel(upstreamModel)
	var baseTimeout int
	for _, mm := range p.Config.ModelMappings {
		if mm.Timeout <= 0 {
			continue
		}
		if mm.Upstream == upstreamModel {
			return time.Duration(mm.Timeout) * time.Second
		}
		if baseTimeout == 0 && BaseUpstreamModel(mm.Upstream) == base {
			baseTimeout = mm.Timeout
		}
	}
	if baseTimeout > 0 {
		return time.Duration(baseTimeout) * time.Second
	}
	return time.Duration(p.Config.Timeout) * time.Second
}

// IsModelHealthy 检查指定供应商内该条目所属基名当前是否健康
func (m *Manager) IsModelHealthy(p *Provider, upstreamModel string) bool {
	if p == nil {
		return false
	}
	base := BaseUpstreamModel(upstreamModel)
	if health, exists := p.modelHealths[base]; exists {
		return health.Healthy.Load()
	}
	return true
}

// GetProviderModels 获取所有支持指定别名的 ProviderModel 组合（按优先级和权重排序）
// 排序规则：Model.Priority ASC, Provider.Priority ASC, Model.Weight DESC, Provider.Weight DESC（不相加、不相乘）
func (m *Manager) GetProviderModels(alias string) []ProviderModel {
	return m.GetProviderModelsFiltered(alias, nil, nil)
}

// GetProviderModelsFiltered 获取所有支持指定别名且满足过滤条件的 ProviderModel 组合（按优先级和权重排序）
// filter 返回 false 时跳过该模型，并在提供 onSkip 时触发回调
func (m *Manager) GetProviderModelsFiltered(alias string, filter func(ModelMapping) bool, onSkip func(ProviderModel)) []ProviderModel {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var candidates []ProviderModel
	var unhealthyFallback []ProviderModel

	// 收集所有支持该别名的 ProviderModel（先按 filter 过滤，再按模型健康状态区分）
	for _, p := range m.providers {
		indices, ok := p.modelIndex[alias]
		if !ok {
			continue
		}
		for _, idx := range indices {
			mm := p.Config.ModelMappings[idx]
			pm := ProviderModel{
				Provider: p,
				Mapping:  mm,
			}
			if filter != nil && !filter(mm) {
				if onSkip != nil {
					onSkip(pm)
				}
				continue
			}
			// 检查该条目所属基名是否健康（同供应商内同基名共享健康状态，熔断时该基名所有条目一并跳过）
			baseUpstream := BaseUpstreamModel(mm.Upstream)
			if health, exists := p.modelHealths[baseUpstream]; exists && health.Healthy.Load() {
				candidates = append(candidates, pm)
			} else {
				unhealthyFallback = append(unhealthyFallback, pm)
			}
		}
	}

	// 如果没有健康的，使用不健康的（作为最后手段）
	if len(candidates) == 0 {
		candidates = unhealthyFallback
	}

	// 排序规则：先模型优先级（小到大），相同时再看供应商优先级（小到大），
	// 再按模型权重（大到小），模型权重相同时再看供应商权重（大到小）
	if len(candidates) <= 1 {
		return candidates
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return compareProviderModelOrder(candidates[i], candidates[j]) < 0
	})

	return candidates
}

// compareProviderModelOrder 比较两个候选模型的排序顺序（类似 SQL ORDER BY）
// 规则：Model.Priority ASC, Provider.Priority ASC, Model.Weight DESC, Provider.Weight DESC
func compareProviderModelOrder(a, b ProviderModel) int {
	if a.Mapping.Priority != b.Mapping.Priority {
		if a.Mapping.Priority < b.Mapping.Priority {
			return -1
		}
		return 1
	}
	if a.Provider.Config.Priority != b.Provider.Config.Priority {
		if a.Provider.Config.Priority < b.Provider.Config.Priority {
			return -1
		}
		return 1
	}
	if a.Mapping.Weight != b.Mapping.Weight {
		if a.Mapping.Weight > b.Mapping.Weight {
			return -1
		}
		return 1
	}
	if a.Provider.Config.Weight != b.Provider.Config.Weight {
		if a.Provider.Config.Weight > b.Provider.Config.Weight {
			return -1
		}
		return 1
	}
	return 0
}

// GetTimeout 获取 ProviderModel 的有效超时时间
// 如果模型单独配置了 timeout > 0 则使用模型配置，否则回退到供应商超时配置
func (pm *ProviderModel) GetTimeout() time.Duration {
	if pm.Mapping.Timeout > 0 {
		return time.Duration(pm.Mapping.Timeout) * time.Second
	}
	return time.Duration(pm.Provider.Config.Timeout) * time.Second
}

// GetTimeoutSeconds 获取 ProviderModel 的有效超时秒数
func (pm *ProviderModel) GetTimeoutSeconds() int {
	if pm.Mapping.Timeout > 0 {
		return pm.Mapping.Timeout
	}
	return pm.Provider.Config.Timeout
}

// GetTimeout 获取 ModelMapping 的有效超时时间（需传入供应商默认超时秒数）
func (mm *ModelMapping) GetTimeout(providerTimeout int) time.Duration {
	if mm.Timeout > 0 {
		return time.Duration(mm.Timeout) * time.Second
	}
	return time.Duration(providerTimeout) * time.Second
}

// SelectProviderModel 从同优先级组中按权重选择一个（用于负载均衡）
func (m *Manager) SelectProviderModel(alias string) *ProviderModel {
	return m.SelectProviderModelFrom(m.GetProviderModels(alias))
}

// SelectProviderModelFrom 从候选列表中按最高优先级组选择一个首选模型
// 优先级规则：先比 Model.Priority（小到大），相同时再比 Provider.Priority（小到大）
// 权重规则：同优先级组内优先按 Model.Weight 加权轮询；Model.Weight 相同时再按 Provider.Weight 加权轮询
func (m *Manager) SelectProviderModelFrom(candidates []ProviderModel) *ProviderModel {
	if len(candidates) == 0 {
		return nil
	}

	// 找出最高优先级（Model.Priority ASC, Provider.Priority ASC）
	bestModelPriority := candidates[0].Mapping.Priority
	bestProviderPriority := candidates[0].Provider.Config.Priority
	for _, pm := range candidates[1:] {
		if pm.Mapping.Priority < bestModelPriority ||
			(pm.Mapping.Priority == bestModelPriority && pm.Provider.Config.Priority < bestProviderPriority) {
			bestModelPriority = pm.Mapping.Priority
			bestProviderPriority = pm.Provider.Config.Priority
		}
	}

	// 筛选出最高优先级组
	var topPriority []ProviderModel
	for _, pm := range candidates {
		if pm.Mapping.Priority == bestModelPriority && pm.Provider.Config.Priority == bestProviderPriority {
			topPriority = append(topPriority, pm)
		}
	}

	if len(topPriority) == 1 {
		return &topPriority[0]
	}

	// 同优先级组内按 Model.Weight 降序分组（不与 Provider.Weight 相乘）
	groupMap := make(map[int][]ProviderModel)
	modelWeights := make([]int, 0)
	for _, pm := range topPriority {
		mw := pm.Mapping.Weight
		if mw <= 0 {
			mw = 1
		}
		if _, exists := groupMap[mw]; !exists {
			modelWeights = append(modelWeights, mw)
		}
		groupMap[mw] = append(groupMap[mw], pm)
	}
	sort.Slice(modelWeights, func(i, j int) bool {
		return modelWeights[i] > modelWeights[j]
	})

	// 加权轮询选择模型权重组；若所有候选模型权重相同，直接进入供应商权重轮询
	counter := m.roundRobinCounter.Add(1)
	var selectedGroup []ProviderModel
	if len(modelWeights) == 1 {
		selectedGroup = groupMap[modelWeights[0]]
	} else {
		totalModelWeight := 0
		for _, mw := range modelWeights {
			totalModelWeight += mw * len(groupMap[mw])
		}
		targetWeight := int((counter - 1) % uint64(totalModelWeight))
		currentWeight := 0
		for _, mw := range modelWeights {
			currentWeight += mw * len(groupMap[mw])
			if targetWeight < currentWeight {
				selectedGroup = groupMap[mw]
				break
			}
		}
		if len(selectedGroup) == 0 {
			selectedGroup = groupMap[modelWeights[0]]
		}
	}

	if len(selectedGroup) == 1 {
		return &selectedGroup[0]
	}

	// 模型权重相同的候选之间按 Provider.Weight 降序排序并加权轮询
	sort.SliceStable(selectedGroup, func(i, j int) bool {
		return selectedGroup[i].Provider.Config.Weight > selectedGroup[j].Provider.Config.Weight
	})
	totalProviderWeight := 0
	for _, pm := range selectedGroup {
		pw := pm.Provider.Config.Weight
		if pw <= 0 {
			pw = 1
		}
		totalProviderWeight += pw
	}
	providerCounter := counter - 1
	if len(modelWeights) > 1 {
		providerCounter = m.tieBreakCounter.Add(1) - 1
	}
	targetProviderWeight := int(providerCounter % uint64(totalProviderWeight))
	currentProviderWeight := 0
	for i := range selectedGroup {
		pw := selectedGroup[i].Provider.Config.Weight
		if pw <= 0 {
			pw = 1
		}
		currentProviderWeight += pw
		if targetProviderWeight < currentProviderWeight {
			return &selectedGroup[i]
		}
	}

	return &selectedGroup[0]
}

// supportsModel 检查供应商是否支持模型
func (m *Manager) supportsModel(p *Provider, model string) bool {
	if _, ok := p.modelIndex[model]; ok {
		return true
	}
	if len(p.Config.ModelMappings) == 0 {
		return true
	}
	return false
}

// resetBaseConsecutiveFailures 重置同供应商下指定基名所有条目的连续失败计数（基名从异常恢复健康时调用）
func (p *Provider) resetBaseConsecutiveFailures(baseUpstream string) {
	for _, mm := range p.Config.ModelMappings {
		if BaseUpstreamModel(mm.Upstream) != baseUpstream {
			continue
		}
		if stats, exists := p.modelStats[statsKey(mm.Alias, mm.Upstream)]; exists {
			stats.ConsecutiveFailures.Store(0)
		}
	}
}

// RecordSuccess 记录成功请求
func (m *Manager) RecordSuccess(p *Provider, alias string, upstreamModel string) {
	m.resetDailyCountersIfNeeded()
	p.totalReqs.Add(1)
	p.successReqs.Add(1)

	// 记录 alias+完整条目名 的条目级统计数据，并清零本条目的连续失败计数
	key := statsKey(alias, upstreamModel)
	if stats, exists := p.modelStats[key]; exists {
		stats.TodaySuccess.Add(1)
		stats.TotalSuccess.Add(1)
		stats.ConsecutiveFailures.Store(0)
	}

	// 同基名共享健康状态：若此前处于异常状态，则联动恢复同基名全部条目并重置其连续失败计数
	baseUpstream := BaseUpstreamModel(upstreamModel)
	if health, exists := p.modelHealths[baseUpstream]; exists {
		health.RecoveryAttempts.Store(0)
		if !health.Healthy.Load() {
			health.Healthy.Store(true)
			health.UnhealthySince.Store(0)
			p.resetBaseConsecutiveFailures(baseUpstream)
			log_helper.Info(fmt.Sprintf("💚 Provider %s upstream model %s recovered and marked as healthy", p.Config.Name, baseUpstream))
		}
	}
}

// RecordFailure 记录失败请求
func (m *Manager) RecordFailure(p *Provider, alias string, upstreamModel string) {
	m.RecordFailureWithPath(p, alias, upstreamModel, "")
}

// RecordFailureWithPath 记录失败请求，并保存失败接口用于恢复探测
func (m *Manager) RecordFailureWithPath(p *Provider, alias string, upstreamModel string, path string) {
	m.resetDailyCountersIfNeeded()
	p.totalReqs.Add(1)

	// 记录 alias+完整条目名 的条目级统计数据及独立连续失败计数
	var failures int32
	threshold := m.maxFailures
	key := statsKey(alias, upstreamModel)
	if stats, exists := p.modelStats[key]; exists {
		stats.TodayFailure.Add(1)
		stats.TotalFailure.Add(1)
		failures = stats.ConsecutiveFailures.Add(1)
		if stats.maxFailures > 0 {
			threshold = stats.maxFailures
		}
	}

	// 仅当该条目自身连续失败达到阈值时，将同供应商内同基名共享健康状态标记为异常
	baseUpstream := BaseUpstreamModel(upstreamModel)
	if health, exists := p.modelHealths[baseUpstream]; exists {
		health.LastFailure.Store(time.Now().Unix())
		if path != "" {
			health.lastFailurePath.Store(path)
		}

		if int(failures) >= threshold && health.Healthy.Load() {
			health.Healthy.Store(false)
			health.UnhealthySince.Store(time.Now().Unix())
			if upstreamModel != baseUpstream {
				log_helper.Warning(fmt.Sprintf("🔴 Provider %s model %s (%s, base: %s) marked as unhealthy after %d consecutive failures", p.Config.Name, alias, upstreamModel, baseUpstream, failures))
			} else {
				log_helper.Warning(fmt.Sprintf("🔴 Provider %s model %s (%s) marked as unhealthy after %d consecutive failures", p.Config.Name, alias, upstreamModel, failures))
			}
		}
	}
}

// statsKey 获取模型统计key
func statsKey(alias string, upstreamModel string) string {
	return alias + "|" + upstreamModel
}

// currentStatsDate 获取当前统计日期
func currentStatsDate() string {
	return time.Now().Format(statsDateLayout)
}

// currentDate 获取当前缓存统计日期
func (m *Manager) currentDate() string {
	if value := m.currentStatsDate.Load(); value != nil {
		if date, ok := value.(string); ok && date != "" {
			return date
		}
	}
	date := currentStatsDate()
	m.currentStatsDate.Store(date)
	return date
}

// StartBackgroundWorkers 启动后台健康检查任务
func (m *Manager) StartBackgroundWorkers() {
	m.startOnce.Do(func() {
		m.workerWg.Add(1)
		go m.startHealthCheck()
	})
}

// resetDailyCountersIfNeeded 跨天时重置今日统计
func (m *Manager) resetDailyCountersIfNeeded() {
	currentDate := currentStatsDate()

	m.dailyStatsMu.RLock()
	if m.currentDate() == currentDate {
		m.dailyStatsMu.RUnlock()
		return
	}
	m.dailyStatsMu.RUnlock()

	m.dailyStatsMu.Lock()
	defer m.dailyStatsMu.Unlock()

	if m.currentDate() == currentDate {
		return
	}

	m.mu.RLock()
	providers := append([]*Provider(nil), m.providers...)
	m.mu.RUnlock()

	for _, p := range providers {
		p.mu.Lock()
		for _, stats := range p.modelStats {
			stats.TodaySuccess.Store(0)
			stats.TodayFailure.Store(0)
		}
		p.mu.Unlock()
	}

	m.currentStatsDate.Store(currentDate)
}

// buildStatsSnapshot 构建当前配置模型统计快照
func (m *Manager) buildStatsSnapshot() StatsSnapshotFile {
	m.resetDailyCountersIfNeeded()

	m.mu.RLock()
	providers := append([]*Provider(nil), m.providers...)
	m.mu.RUnlock()

	snapshot := StatsSnapshotFile{
		Date:    m.currentDate(),
		SavedAt: time.Now().Format(time.RFC3339),
		Models:  make([]ModelStatsSnapshot, 0),
	}

	for _, p := range providers {
		p.mu.RLock()
		for _, mm := range p.Config.ModelMappings {
			key := statsKey(mm.Alias, mm.Upstream)
			stats, exists := p.modelStats[key]
			if !exists {
				continue
			}
			// 健康状态按基名维度取（同供应商内同基名多条目/多 alias 共享）
			healthy, unhealthySince := true, int64(0)
			recoveryAttempts, lastCheckTime := int32(0), int64(0)
			if health, exists := p.modelHealths[BaseUpstreamModel(mm.Upstream)]; exists {
				healthy = health.Healthy.Load()
				unhealthySince = health.UnhealthySince.Load()
				recoveryAttempts = health.RecoveryAttempts.Load()
				lastCheckTime = health.LastCheckTime.Load()
			}
			snapshot.Models = append(snapshot.Models, ModelStatsSnapshot{
				ProviderName:     p.Config.Name,
				ModelAlias:       mm.Alias,
				UpstreamModel:    mm.Upstream,
				TodaySuccess:     stats.TodaySuccess.Load(),
				TodayFailure:     stats.TodayFailure.Load(),
				TotalSuccess:     stats.TotalSuccess.Load(),
				TotalFailure:     stats.TotalFailure.Load(),
				Healthy:          healthy,
				UnhealthySince:   unhealthySince,
				RecoveryAttempts: recoveryAttempts,
				LastCheckTime:    lastCheckTime,
			})
		}
		p.mu.RUnlock()
	}

	return snapshot
}

// ExportStatsSnapshot 导出模型统计快照（含健康状态）
func (m *Manager) ExportStatsSnapshot() StatsSnapshotFile {
	return m.buildStatsSnapshot()
}

// ImportStatsSnapshot 导入模型统计快照（含健康状态），仅恢复当前配置内的模型
func (m *Manager) ImportStatsSnapshot(snapshot StatsSnapshotFile) {
	m.resetDailyCountersIfNeeded()
	currentDate := currentStatsDate()
	restoreToday := snapshot.Date == currentDate

	allowedProviders := make(map[string]*Provider, len(m.providers))
	m.mu.RLock()
	for _, p := range m.providers {
		allowedProviders[p.Config.Name] = p
	}
	m.mu.RUnlock()

	// health 按 upstream 维度去重处理：只恢复一次
	restoredHealth := make(map[string]bool)

	for _, item := range snapshot.Models {
		p, exists := allowedProviders[item.ProviderName]
		if !exists {
			continue
		}

		// 恢复统计（alias+upstream 维度）
		key := statsKey(item.ModelAlias, item.UpstreamModel)
		p.mu.RLock()
		stats, exists := p.modelStats[key]
		p.mu.RUnlock()
		if exists {
			stats.TotalSuccess.Store(item.TotalSuccess)
			stats.TotalFailure.Store(item.TotalFailure)
			if restoreToday {
				stats.TodaySuccess.Store(item.TodaySuccess)
				stats.TodayFailure.Store(item.TodayFailure)
			} else {
				stats.TodaySuccess.Store(0)
				stats.TodayFailure.Store(0)
			}
		}

		// 恢复健康状态（按供应商 + 上游基名维度去重）
		baseUpstream := BaseUpstreamModel(item.UpstreamModel)
		if !restoredHealth[item.ProviderName+"|"+baseUpstream] {
			p.mu.RLock()
			health, exists := p.modelHealths[baseUpstream]
			p.mu.RUnlock()
			if exists {
				health.Healthy.Store(item.Healthy)
				health.UnhealthySince.Store(item.UnhealthySince)
				health.RecoveryAttempts.Store(item.RecoveryAttempts)
				health.LastCheckTime.Store(item.LastCheckTime)
			}
			restoredHealth[item.ProviderName+"|"+baseUpstream] = true
		}
	}

	m.currentStatsDate.Store(currentDate)
}

// LoadStatsFromFile 从JSON文件恢复模型统计
func (m *Manager) LoadStatsFromFile() error {
	var snapshot StatsSnapshotFile
	loaded, err := persist_helper.LoadJSONFile(m.statsPersistPath, &snapshot)
	if err != nil || !loaded {
		return err
	}
	m.ImportStatsSnapshot(snapshot)
	return nil
}

// SaveStatsToFile 将模型统计原子写入JSON文件
func (m *Manager) SaveStatsToFile() error {
	m.saveMutex.Lock()
	defer m.saveMutex.Unlock()

	return persist_helper.SaveJSONFileAtomic(m.statsPersistPath, m.buildStatsSnapshot())
}

// startHealthCheck 启动健康检查
func (m *Manager) startHealthCheck() {
	defer m.workerWg.Done()
	ticker := time.NewTicker(m.healthCheckPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopChan:
			return
		case <-ticker.C:
			m.checkAndRecover()

			// 检查完成后，清空 ticker channel 中可能堆积的事件
		drainLoop:
			for {
				select {
				case <-ticker.C:
				default:
					break drainLoop
				}
			}
			// 重置定时器，确保下一次检查在完整周期后触发
			ticker.Reset(m.healthCheckPeriod)
		}
	}
}

// checkAndRecover 检查并恢复不健康的upstream模型
func (m *Manager) checkAndRecover() {
	m.mu.RLock()
	providers := m.providers
	m.mu.RUnlock()

	for _, p := range providers {
		p.mu.RLock()
		healths := p.modelHealths
		p.mu.RUnlock()

		for upstream, health := range healths {
			if !health.Healthy.Load() {
				// 获取互斥锁，确保同一时间只有一个检查在执行
				health.recoverMutex.Lock()
				// 使用退避策略计算该模型的有效恢复间隔
				effectiveInterval := m.effectiveRecoveryInterval(health.RecoveryAttempts.Load())
				// 在锁内重新获取当前时间，确保时间检查的准确性
				now := time.Now().UnixNano()
				lastCheckTime := health.LastCheckTime.Load()
				if now-lastCheckTime >= effectiveInterval {
					// 更新检查时间
					health.LastCheckTime.Store(now)
					// 同步执行检查
					m.tryRecoverModel(p, upstream)
				}
				health.recoverMutex.Unlock()
			}
		}
	}
}

// tryRecoverModel 尝试恢复upstream模型
func (m *Manager) tryRecoverModel(p *Provider, upstreamModel string) {
	// 第一步：先检查 /v1/models 接口
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.Config.Timeout)*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", p.Config.BaseURL+"/v1/models", nil)
	if err != nil {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: create request failed: %v", p.Config.Name, upstreamModel, err))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}
	req.Header.Set("Authorization", "Bearer "+p.Config.APIKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: models API failed: %v", p.Config.Name, upstreamModel, err))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: models API returned %d", p.Config.Name, upstreamModel, resp.StatusCode))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}

	// 第二步：根据上次失败接口选择轻量探测
	if isImageFailurePath(recoveryPath(p, upstreamModel)) {
		m.tryRecoverImageModel(p, upstreamModel)
		return
	}

	m.tryRecoverChatModel(p, upstreamModel)
}

func recoveryPath(p *Provider, upstreamModel string) string {
	if health, exists := p.modelHealths[upstreamModel]; exists {
		if value := health.lastFailurePath.Load(); value != nil {
			if path, ok := value.(string); ok {
				return path
			}
		}
	}
	return ""
}

func isImageFailurePath(path string) bool {
	return strings.HasPrefix(path, "/v1/images/")
}

func (m *Manager) tryRecoverImageModel(p *Provider, upstreamModel string) {
	testCtx, testCancel := context.WithTimeout(context.Background(), p.GetModelTimeout(upstreamModel))
	defer testCancel()

	testReqBody := []byte(fmt.Sprintf(`{"model":"%s","prompt":"a small cat","n":1,"size":"1024x1024"}`, upstreamModel))
	testReq, err := http.NewRequestWithContext(testCtx, "POST", p.Config.BaseURL+"/v1/images/generations", bytes.NewReader(testReqBody))
	if err != nil {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: create image generations request failed: %v", p.Config.Name, upstreamModel, err))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}

	testReq.Header.Set("Authorization", "Bearer "+p.Config.APIKey)
	testReq.Header.Set("Content-Type", "application/json")

	testResp, err := p.httpClient.Do(testReq)
	if err != nil {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: image generations API failed: %v", p.Config.Name, upstreamModel, err))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}
	defer testResp.Body.Close()

	if testResp.StatusCode == http.StatusOK || testResp.StatusCode == http.StatusBadRequest {
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.Healthy.Store(true)
			health.RecoveryAttempts.Store(0)
			health.UnhealthySince.Store(0)
			p.resetBaseConsecutiveFailures(upstreamModel)
		}
		log_helper.Info(fmt.Sprintf("💚 Recovery check %s/%s: recovered by image generations (status %d)", p.Config.Name, upstreamModel, testResp.StatusCode))
	} else {
		attempts := int32(0)
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
			attempts = health.RecoveryAttempts.Load()
		}
		nextInterval := time.Duration(m.effectiveRecoveryInterval(attempts))
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: image generations returned %d, still unhealthy (attempts=%d, next check in ~%s)", p.Config.Name, upstreamModel, testResp.StatusCode, attempts, nextInterval))
	}
}

func (m *Manager) tryRecoverChatModel(p *Provider, upstreamModel string) {
	testCtx, testCancel := context.WithTimeout(context.Background(), p.GetModelTimeout(upstreamModel))
	defer testCancel()

	testReqBody := []byte(fmt.Sprintf(`{"model":"%s","messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":false}`, upstreamModel))
	testReq, err := http.NewRequestWithContext(testCtx, "POST", p.Config.BaseURL+"/v1/chat/completions", bytes.NewReader(testReqBody))
	if err != nil {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: create completions request failed: %v", p.Config.Name, upstreamModel, err))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}

	testReq.Header.Set("Authorization", "Bearer "+p.Config.APIKey)
	testReq.Header.Set("Content-Type", "application/json")

	testResp, err := p.httpClient.Do(testReq)
	if err != nil {
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: completions API failed: %v", p.Config.Name, upstreamModel, err))
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
		}
		return
	}
	defer testResp.Body.Close()

	// 检查completions响应：200表示成功，或者400表示模型可能不兼容但服务可用
	if testResp.StatusCode == http.StatusOK || testResp.StatusCode == http.StatusBadRequest {
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.Healthy.Store(true)
			health.RecoveryAttempts.Store(0)
			health.UnhealthySince.Store(0)
			p.resetBaseConsecutiveFailures(upstreamModel)
		}
		log_helper.Info(fmt.Sprintf("💚 Recovery check %s/%s: recovered (status %d)", p.Config.Name, upstreamModel, testResp.StatusCode))
	} else {
		attempts := int32(0)
		if health, exists := p.modelHealths[upstreamModel]; exists {
			health.RecoveryAttempts.Add(1)
			attempts = health.RecoveryAttempts.Load()
		}
		nextInterval := time.Duration(m.effectiveRecoveryInterval(attempts))
		log_helper.Warning(fmt.Sprintf("🔍 Recovery check %s/%s: completions returned %d, still unhealthy (attempts=%d, next check in ~%s)", p.Config.Name, upstreamModel, testResp.StatusCode, attempts, nextInterval))
	}
}

// effectiveRecoveryInterval 根据连续恢复探测失败次数计算有效恢复间隔（纳秒）
// 公式: min(recoveryInterval * backoffFactor^attempts, recoveryMaxInterval)
// attempts <= 0 或 backoffFactor <= 1.0 时返回基础间隔
func (m *Manager) effectiveRecoveryInterval(attempts int32) int64 {
	if attempts <= 0 || m.recoveryBackoffFactor <= 1.0 {
		return m.recoveryInterval.Nanoseconds()
	}
	multiplier := math.Pow(m.recoveryBackoffFactor, float64(attempts))
	effective := float64(m.recoveryInterval.Nanoseconds()) * multiplier
	maxNanos := m.recoveryMaxInterval.Nanoseconds()
	if effective > float64(maxNanos) {
		return maxNanos
	}
	return int64(effective)
}

// HealthCheckResult 健康检查结果
type HealthCheckResult struct {
	ProviderName  string `json:"provider_name"`
	UpstreamModel string `json:"upstream_model"`
	Healthy       bool   `json:"healthy"`
}

// checkTarget 健康检查目标
type checkTarget struct {
	provider *Provider
	upstream string
}

// CheckHealthNow 立即执行健康检查，复用 tryRecoverModel，与定时健康检查逻辑完全一致。
// 如果 providerName 和 upstreamModel 非空，检查指定模型；否则检查所有异常模型。
func (m *Manager) CheckHealthNow(providerName, upstreamModel string) []HealthCheckResult {
	// 收集检查目标
	var targets []checkTarget

	if providerName != "" && upstreamModel != "" {
		// 单个检查：按基名查找指定供应商的共享健康状态
		targetBase := BaseUpstreamModel(upstreamModel)
		m.mu.RLock()
		for _, p := range m.providers {
			if p.Config.Name == providerName {
				if _, exists := p.modelHealths[targetBase]; exists {
					targets = append(targets, checkTarget{provider: p, upstream: targetBase})
				}
				break
			}
		}
		m.mu.RUnlock()
		// 未找到目标，直接返回失败
		if len(targets) == 0 {
			return []HealthCheckResult{{ProviderName: providerName, UpstreamModel: targetBase, Healthy: false}}
		}
	} else {
		// 批量检查：收集所有异常模型
		m.mu.RLock()
		for _, p := range m.providers {
			p.mu.RLock()
			for upstream, health := range p.modelHealths {
				if !health.Healthy.Load() {
					targets = append(targets, checkTarget{provider: p, upstream: upstream})
				}
			}
			p.mu.RUnlock()
		}
		m.mu.RUnlock()
	}

	// 统一执行检查
	var results []HealthCheckResult
	for _, t := range targets {
		health := t.provider.modelHealths[t.upstream]
		health.recoverMutex.Lock()
		health.LastCheckTime.Store(time.Now().UnixNano())
		m.tryRecoverModel(t.provider, t.upstream)
		healthy := health.Healthy.Load()
		health.recoverMutex.Unlock()
		results = append(results, HealthCheckResult{
			ProviderName:  t.provider.Config.Name,
			UpstreamModel: t.upstream,
			Healthy:       healthy,
		})
	}
	return results
}

// Stop 停止管理器后台健康检查
func (m *Manager) Stop() {
	m.stopOnce.Do(func() {
		close(m.stopChan)
		m.workerWg.Wait()
	})
}

// GetRoundRobinCounter 获取当前轮询计数器值
func (m *Manager) GetRoundRobinCounter() uint64 {
	return m.roundRobinCounter.Load()
}

// SetRoundRobinCounter 设置轮询计数器值（用于热重载时保留状态）
func (m *Manager) SetRoundRobinCounter(value uint64) {
	m.roundRobinCounter.Store(value)
}

// GetStats 获取所有供应商统计信息
func (m *Manager) GetStats() []ProviderStats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	stats := make([]ProviderStats, 0, len(m.providers))
	for _, p := range m.providers {
		total := p.totalReqs.Load()
		success := p.successReqs.Load()
		var rate float64
		if total > 0 {
			rate = float64(success) / float64(total) * 100
		}

		// 收集模型健康状态：遍历 ModelMappings，为每个 alias+upstream 组合生成一行
		p.mu.RLock()
		modelHealths := make([]ProviderModelHealth, 0, len(p.Config.ModelMappings))
		allModelsHealthy := true

		for _, mm := range p.Config.ModelMappings {
			// 获取健康状态（按基名维度共享）
			var healthy bool = true
			var unhealthySince int64
			if health, exists := p.modelHealths[BaseUpstreamModel(mm.Upstream)]; exists {
				healthy = health.Healthy.Load()
				if !healthy {
					allModelsHealthy = false
					unhealthySince = health.UnhealthySince.Load()
				}
			}

			// 获取统计数据（按 alias+upstream 组合）
			key := statsKey(mm.Alias, mm.Upstream)
			var modelTodaySuccess, modelTodayFailure, modelTodayTotal int64
			var modelTotal, modelSuccess, modelFailure int64
			if stats, exists := p.modelStats[key]; exists {
				modelTodaySuccess = stats.TodaySuccess.Load()
				modelTodayFailure = stats.TodayFailure.Load()
				modelTodayTotal = modelTodaySuccess + modelTodayFailure
				modelSuccess = stats.TotalSuccess.Load()
				modelFailure = stats.TotalFailure.Load()
				modelTotal = modelSuccess + modelFailure
			}

			var modelTodayRate float64
			if modelTodayTotal > 0 {
				modelTodayRate = float64(modelTodaySuccess) / float64(modelTodayTotal) * 100
			}

			var modelRate float64
			if modelTotal > 0 {
				modelRate = float64(modelSuccess) / float64(modelTotal) * 100
			}

			modelHealths = append(modelHealths, ProviderModelHealth{
				ProviderName:      p.Config.Name,
				ModelAlias:        mm.Alias,
				UpstreamModel:     mm.Upstream,
				Healthy:           healthy,
				UnhealthySince:    unhealthySince,
				TodayFailureCount: int32(modelTodayFailure),
				FailureCount:      int32(modelFailure),
				TodaySuccessReqs:  modelTodaySuccess,
				TodayTotalReqs:    modelTodayTotal,
				TodaySuccessRate:  modelTodayRate,
				TotalReqs:         modelTotal,
				SuccessReqs:       modelSuccess,
				SuccessRate:       modelRate,
				Priority:          mm.Priority,
				ProviderPriority:  p.Config.Priority,
				Weight:            mm.Weight,
				ProviderWeight:    p.Config.Weight,
				Timeout:           mm.Timeout,
				Features:          mm.Features,
			})
		}
		p.mu.RUnlock()

		// Provider 级别的累计失败次数
		failure := total - success

		stats = append(stats, ProviderStats{
			Name:         p.Config.Name,
			Healthy:      allModelsHealthy,
			FailureCount: int32(failure),
			TotalReqs:    total,
			SuccessReqs:  success,
			SuccessRate:  rate,
			ModelHealths: modelHealths,
		})
	}
	return stats
}

// ResetStats 清空所有模型的成功失败统计数据
func (m *Manager) ResetStats() {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, p := range m.providers {
		p.mu.RLock()
		for _, stats := range p.modelStats {
			stats.TodaySuccess.Store(0)
			stats.TodayFailure.Store(0)
			stats.TotalSuccess.Store(0)
			stats.TotalFailure.Store(0)
		}
		p.mu.RUnlock()
	}
}

// GetAllModels 获取所有可用模型（返回别名）
func (m *Manager) GetAllModels() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	modelSet := make(map[string]struct{})
	for _, p := range m.providers {
		// 添加别名
		for alias := range p.modelIndex {
			modelSet[alias] = struct{}{}
		}
	}

	models := make([]string, 0, len(modelSet))
	for model := range modelSet {
		models = append(models, model)
	}
	return models
}

// ProxyRequest 代理请求到上游
func (p *Provider) ProxyRequest(ctx context.Context, method, path string, body []byte, headers map[string]string) (*http.Response, error) {
	url := p.Config.BaseURL + path

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request failed: %w", err)
	}

	// 设置请求头
	req.Header.Set("Authorization", "Bearer "+p.Config.APIKey)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if k != "Authorization" && k != "Host" && k != "Content-Length" {
			req.Header.Set(k, v)
		}
	}

	return p.httpClient.Do(req)
}

// ProxyStreamRequest 代理流式请求
func (p *Provider) ProxyStreamRequest(ctx context.Context, path string, body []byte, headers map[string]string) (*http.Response, error) {
	url := p.Config.BaseURL + path

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create stream request failed: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+p.Config.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		if k != "Authorization" && k != "Host" && k != "Accept" && k != "Content-Length" {
			req.Header.Set(k, v)
		}
	}

	return p.streamClient.Do(req)
}
