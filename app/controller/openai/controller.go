package openai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"gin_base/app/helper/log_helper"
	"gin_base/app/middleware"
	"gin_base/app/model"
	"gin_base/app/service/upstream"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// generateRequestID 生成短随机请求ID
func generateRequestID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// formatDuration 将耗时格式化为最多两个时间单位的整数易读形式（500ms / 1s500ms / 1m35s / 2h30m），
// 不使用小数；并左填充至固定宽度 8，使日志中的耗时列对齐（最长为 59s999ms / 59m59s / 99h59m，超出则不再填充）。
func formatDuration(d time.Duration) string {
	var s string
	switch {
	case d < time.Second:
		s = fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		totalMs := int(d.Milliseconds())
		sec := totalMs / 1000
		ms := totalMs % 1000
		if ms == 0 {
			s = fmt.Sprintf("%ds", sec)
		} else {
			s = fmt.Sprintf("%ds%03dms", sec, ms)
		}
	case d < time.Hour:
		s = fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		s = fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%8s", s)
}

// ConfigGetter 定义动态获取配置的接口
type ConfigGetter interface {
	GetManager() *upstream.Manager
	GetMaxRetries() int
	IsDetailLogEnabled() bool
}

// Controller OpenAI 兼容接口控制器
type Controller struct {
	configGetter ConfigGetter // 动态获取配置
}

// detailLogMaxBytes 详情日志单条最大字节数。
// 详情日志为可选开启的排障功能，需覆盖百万级 token 输入（≈4MB）与十万级 token 输出（≈400KB），
// 故取 8MB 使常规 LLM 负载基本全量打印；仅对异常超大 body（如误标 JSON 的二进制）做兜底截断。
// 设为 0 或负数则完全不截断（全量输出）。
const detailLogMaxBytes = 8 * 1024 * 1024

// NewController 创建控制器
func NewController(configGetter ConfigGetter) *Controller {
	return &Controller{
		configGetter: configGetter,
	}
}

// getManager 获取当前的 manager
func (c *Controller) getManager() *upstream.Manager {
	return c.configGetter.GetManager()
}

// getMaxRetries 获取当前的最大重试次数
func (c *Controller) getMaxRetries() int {
	return c.configGetter.GetMaxRetries()
}

// truncateLogJSON 截断过长的日志 JSON
func truncateLogJSON(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("...(truncated, total=%d)", len(s))
}

// compactJSONForLog 将 body 压成单行 JSON 字符串；非 JSON（如 multipart）记元信息
func compactJSONForLog(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "{}"
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		var buf bytes.Buffer
		if err := json.Compact(&buf, trimmed); err == nil {
			return buf.String()
		}
		return string(trimmed)
	}
	// 非 JSON（multipart/binary）
	meta, _ := json.Marshal(map[string]interface{}{
		"_note": "non-json body",
		"size":  len(body),
	})
	return string(meta)
}

// generateRequestTag 生成请求日志标签 "[keyName   ][reqID]"（标识名称占 10 字符宽对齐，无标识时显示 "-"）
func generateRequestTag(ctx *gin.Context) string {
	name := "-"
	if keyCfg, ok := middleware.GetAuthAPIKey(ctx); ok && keyCfg.Name != "" {
		name = keyCfg.Name
	}
	return fmt.Sprintf("[%-10s][%s]", name, generateRequestID())
}

// tokenUsage 响应中解析出的输入/输出 token 数
type tokenUsage struct {
	PromptTokens     int
	CompletionTokens int
	Valid            bool
}

// emptyTokenTag 无 token 统计（失败或上游未返回 usage）时的默认占位，与 formatTokenUsage 等宽对齐
const emptyTokenTag = "[↑       - ↓      -]"

// formatTokenUsage 将输入/输出 token 格式化为等宽固定宽度标签 "[↑ 1000000 ↓ 111111]"
// 输入占 7 位（覆盖百万级上下文），输出占 6 位；无有效 usage 时返回默认占位以保持整列对齐。
func formatTokenUsage(u tokenUsage) string {
	if !u.Valid {
		return emptyTokenTag
	}
	return fmt.Sprintf("[↑ %7d ↓ %6d]", u.PromptTokens, u.CompletionTokens)
}

// extractTokenUsage 从响应 JSON 或单条 SSE 负载中轻量提取输入/输出 token 数。
// 从末尾反向定位 `"usage": {` 并仅解码该子对象（约百字节），避免对完整响应体做 JSON 反序列化，
// 且直接跳过无 usage 或 `"usage": null` 的流式块，保持近零开销。
func extractTokenUsage(data []byte) tokenUsage {
	key := []byte(`"usage"`)
	end := len(data)
	for end > 0 {
		idx := bytes.LastIndex(data[:end], key)
		if idx < 0 {
			return tokenUsage{}
		}
		end = idx
		// 跳过 JSON 字符串内的转义片段（如 \"usage\"）
		if idx > 0 && data[idx-1] == '\\' {
			continue
		}
		i := idx + len(key)
		for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n') {
			i++
		}
		if i >= len(data) || data[i] != ':' {
			continue
		}
		i++
		for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n') {
			i++
		}
		if i >= len(data) || data[i] != '{' {
			continue
		}
		var u struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			InputTokens      int `json:"input_tokens"`
			OutputTokens     int `json:"output_tokens"`
		}
		if err := json.NewDecoder(bytes.NewReader(data[i:])).Decode(&u); err != nil {
			continue
		}
		in := u.PromptTokens
		if in == 0 && u.InputTokens > 0 {
			in = u.InputTokens
		}
		out := u.CompletionTokens
		if out == 0 && u.OutputTokens > 0 {
			out = u.OutputTokens
		}
		if in > 0 || out > 0 {
			return tokenUsage{
				PromptTokens:     in,
				CompletionTokens: out,
				Valid:            true,
			}
		}
	}
	return tokenUsage{}
}

func mergeTokenUsage(dst *tokenUsage, src tokenUsage) {
	if !src.Valid {
		return
	}
	if src.PromptTokens > 0 {
		dst.PromptTokens = src.PromptTokens
	}
	if src.CompletionTokens > 0 {
		dst.CompletionTokens = src.CompletionTokens
	}
	dst.Valid = true
}

// maybeLogBody 在详情日志开启时打印请求/响应 JSON。
// prefix 为 "request" 或 "model #n operation -> provider/upstream response"，保持 reqTag 本身不变。
func (c *Controller) maybeLogBody(emoji, reqTag string, startTime time.Time, prefix string, body []byte) {
	if !c.configGetter.IsDetailLogEnabled() || len(body) == 0 {
		return
	}
	log_helper.Info(fmt.Sprintf("%s %s[%s]%s %s: %s", emoji, reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, prefix, truncateLogJSON(compactJSONForLog(body), detailLogMaxBytes)))
}

func responseLogPrefix(aliasModel, attemptTag, operation string, pm upstream.ProviderModel) string {
	return fmt.Sprintf("%s %s %s -> %s/%s response", aliasModel, attemptTag, operation, pm.Provider.Config.Name, pm.Mapping.Upstream)
}

func formatAttemptTag(index int) string {
	tag := fmt.Sprintf("#%d", index+1)
	if index > 0 {
		tag += "(retry)"
	}
	return tag
}

func (c *Controller) maybeLogUpstreamError(reqTag string, startTime time.Time, errMsg string, triedProviders []string) {
	if !c.configGetter.IsDetailLogEnabled() {
		return
	}
	body := []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"upstream_error","tried":%q}}`, errMsg, strings.Join(triedProviders, ",")))
	c.maybeLogBody("📤", reqTag, startTime, "response", body)
}

func (c *Controller) readBodyForDetailLog(r io.Reader) []byte {
	if !c.configGetter.IsDetailLogEnabled() {
		return nil
	}
	body, _ := io.ReadAll(r)
	return body
}

func streamLinePayload(line []byte) []byte {
	data := bytes.TrimSpace(line)
	if bytes.HasPrefix(data, []byte("data:")) {
		data = bytes.TrimSpace(data[len("data:"):])
	}
	return data
}

func assembleStreamLinesJSON(lines [][]byte) []byte {
	chunks := make([][]byte, 0, len(lines))
	for _, line := range lines {
		chunks = append(chunks, streamLinePayload(line))
	}
	return assembleStreamFinalJSON(chunks)
}

func processStreamLines(lines [][]byte, upstreamModel, aliasModel string) [][]byte {
	replaced := make([][]byte, 0, len(lines))
	for _, line := range lines {
		replaced = append(replaced, processStreamLine(line, upstreamModel, aliasModel))
	}
	return replaced
}

func (c *Controller) maybeLogStreamLines(reqTag string, startTime time.Time, prefix string, lines [][]byte, upstreamModel, aliasModel string) {
	if !c.configGetter.IsDetailLogEnabled() {
		return
	}
	body := assembleStreamLinesJSON(processStreamLines(lines, upstreamModel, aliasModel))
	c.maybeLogBody("📤", reqTag, startTime, prefix, body)
}

// ChatCompletions 处理 /v1/chat/completions 请求
func (c *Controller) ChatCompletions(ctx *gin.Context) {
	// 读取原始请求体
	bodyBytes, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}

	// 解析基本字段用于路由和验证
	var req model.ChatCompletionRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	// 验证必要字段
	if req.Model == "" {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if len(req.Messages) == 0 {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "messages is required")
		return
	}

	// 生成请求日志标签用于追踪
	reqTag := generateRequestTag(ctx)

	// 检查当前 API Key 是否有权访问目标模型
	if !c.checkModelAccess(ctx, req.Model, reqTag, "") {
		return
	}

	// 若请求包含图片，跳过配置了「不支持图片」特性的模型
	var providerModels []upstream.ProviderModel
	var skippedNoImage []string
	if hasImageInMessages(req.Messages) {
		allModels := c.getManager().GetProviderModelsFiltered(req.Model, func(mm upstream.ModelMapping) bool {
			return !mm.HasFeature(upstream.FeatureNoImage)
		}, func(pm upstream.ProviderModel) {
			skippedNoImage = append(skippedNoImage, fmt.Sprintf("%s/%s", pm.Provider.Config.Name, pm.Mapping.Upstream))
		})
		if len(skippedNoImage) > 0 {
			log_helper.Info(fmt.Sprintf("⏭️ %s[     0ms]%s %s skip image-unsupported: %s", reqTag, emptyTokenTag, req.Model, strings.Join(skippedNoImage, ", ")))
		}
		providerModels = c.loadBalanceProviderModels(allModels)
	} else {
		providerModels = c.getLoadBalancedProviderModels(req.Model)
	}

	if len(providerModels) == 0 {
		msg := "no provider available for model: " + req.Model
		if len(skippedNoImage) > 0 {
			msg += " (image input not supported)"
		}
		log_helper.Error(fmt.Sprintf("⛔ %s[     0ms]%s %s %s", reqTag, emptyTokenTag, req.Model, msg))
		c.sendError(ctx, http.StatusServiceUnavailable, "service_unavailable", msg)
		return
	}

	headers := copyRequestHeaders(ctx)

	// 保存原始模型名（别名）
	aliasModel := req.Model

	if req.Stream {
		c.handleStreamRequest(ctx, providerModels, bodyBytes, headers, aliasModel, reqTag)
	} else {
		c.handleNonStreamRequest(ctx, providerModels, bodyBytes, headers, aliasModel, reqTag)
	}
}

// ImagesGenerations 处理 /v1/images/generations 请求
func (c *Controller) ImagesGenerations(ctx *gin.Context) {
	bodyBytes, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}

	var req model.ImageGenerationRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if req.Model == "" {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if req.Prompt == "" {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "prompt is required")
		return
	}

	reqTag := generateRequestTag(ctx)
	if !c.checkModelAccess(ctx, req.Model, reqTag, "image generations") {
		return
	}
	providerModels := c.getLoadBalancedProviderModels(req.Model)
	if len(providerModels) == 0 {
		log_helper.Error(fmt.Sprintf("⛔ %s[     0ms]%s %s image generations no provider available for model: %s", reqTag, emptyTokenTag, req.Model, req.Model))
		c.sendError(ctx, http.StatusServiceUnavailable, "service_unavailable", "no provider available for model: "+req.Model)
		return
	}

	if req.Stream {
		c.handleProxyStreamRequest(ctx, providerModels, bodyBytes, copyRequestHeaders(ctx), req.Model, reqTag, "/v1/images/generations", "image generations", processJSONProxyBody, false)
		return
	}

	c.handleProxyRequest(ctx, providerModels, bodyBytes, copyRequestHeaders(ctx), req.Model, reqTag, "/v1/images/generations", "image generations", processJSONProxyBody)
}

// ImagesEdits 处理 /v1/images/edits 请求
func (c *Controller) ImagesEdits(ctx *gin.Context) {
	bodyBytes, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}

	contentType := ctx.GetHeader("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(contentType)
	headers := copyRequestHeaders(ctx)

	if mediaType == "application/json" || mediaType == "" {
		var req model.ImageEditRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		if req.Model == "" {
			c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "model is required")
			return
		}
		if req.Prompt == "" {
			c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "prompt is required")
			return
		}

		reqTag := generateRequestTag(ctx)
		if !c.checkModelAccess(ctx, req.Model, reqTag, "image edits") {
			return
		}
		providerModels := c.getLoadBalancedProviderModels(req.Model)
		if len(providerModels) == 0 {
			log_helper.Error(fmt.Sprintf("⛔ %s[     0ms]%s %s image edits no provider available for model: %s", reqTag, emptyTokenTag, req.Model, req.Model))
			c.sendError(ctx, http.StatusServiceUnavailable, "service_unavailable", "no provider available for model: "+req.Model)
			return
		}

		if req.Stream {
			c.handleProxyStreamRequest(ctx, providerModels, bodyBytes, headers, req.Model, reqTag, "/v1/images/edits", "image edits", processJSONProxyBody, false)
			return
		}

		c.handleProxyRequest(ctx, providerModels, bodyBytes, headers, req.Model, reqTag, "/v1/images/edits", "image edits", processJSONProxyBody)
		return
	}

	if strings.HasPrefix(mediaType, "multipart/form-data") {
		aliasModel, err := validateImageEditMultipart(bodyBytes, contentType)
		if err != nil {
			c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}

		reqTag := generateRequestTag(ctx)
		if !c.checkModelAccess(ctx, aliasModel, reqTag, "image edits") {
			return
		}
		providerModels := c.getLoadBalancedProviderModels(aliasModel)
		if len(providerModels) == 0 {
			log_helper.Error(fmt.Sprintf("⛔ %s[     0ms]%s %s image edits no provider available for model: %s", reqTag, emptyTokenTag, aliasModel, aliasModel))
			c.sendError(ctx, http.StatusServiceUnavailable, "service_unavailable", "no provider available for model: "+aliasModel)
			return
		}

		processor := func(body []byte, headers map[string]string, pm upstream.ProviderModel, aliasModel string) ([]byte, map[string]string) {
			return processMultipartProxyBody(body, headers, pm, aliasModel, contentType)
		}
		if multipartHasStream(bodyBytes, contentType) {
			c.handleProxyStreamRequest(ctx, providerModels, bodyBytes, headers, aliasModel, reqTag, "/v1/images/edits", "image edits", processor, false)
			return
		}
		c.handleProxyRequest(ctx, providerModels, bodyBytes, headers, aliasModel, reqTag, "/v1/images/edits", "image edits", processor)
		return
	}

	c.sendError(ctx, http.StatusBadRequest, "invalid_request_error", "unsupported content type")
}

func copyRequestHeaders(ctx *gin.Context) map[string]string {
	headers := make(map[string]string)
	for k, v := range ctx.Request.Header {
		if len(v) > 0 && k != "Authorization" && k != "Host" && k != "Content-Length" {
			headers[k] = v[0]
		}
	}
	return headers
}

// hasImageInMessages 检查聊天消息中是否包含图片内容
func hasImageInMessages(messages []model.ChatMessage) bool {
	for _, msg := range messages {
		parts, ok := msg.Content.([]interface{})
		if !ok {
			continue
		}
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]interface{})
			if !ok {
				continue
			}
			if partType, ok := part["type"].(string); ok {
				if partType == "image_url" || partType == "input_image" || partType == "image" {
					return true
				}
			}
			if imgURL, exists := part["image_url"]; exists && imgURL != nil {
				if s, isStr := imgURL.(string); !isStr || s != "" {
					return true
				}
			}
		}
	}
	return false
}

// getLoadBalancedProviderModels 获取负载均衡后的 ProviderModel 列表
// 首选的 provider 会被放在第一位，其余按优先级/权重顺序排列用于故障转移
func (c *Controller) getLoadBalancedProviderModels(alias string) []upstream.ProviderModel {
	return c.loadBalanceProviderModels(c.getManager().GetProviderModels(alias))
}

func (c *Controller) loadBalanceProviderModels(allModels []upstream.ProviderModel) []upstream.ProviderModel {
	if len(allModels) <= 1 {
		return allModels
	}

	// 使用负载均衡选择首选 ProviderModel
	selected := c.getManager().SelectProviderModelFrom(allModels)
	if selected == nil {
		return allModels
	}

	// 重排列表：把选中的放在第一位，其余保持原顺序
	result := make([]upstream.ProviderModel, 0, len(allModels))
	result = append(result, *selected)

	skippedSelected := false
	for _, pm := range allModels {
		// 跳过已选中的（通过 Provider 指针和完整条目 Upstream 模型名判断，仅跳过一次）
		if !skippedSelected && pm.Provider == selected.Provider && pm.Mapping.Upstream == selected.Mapping.Upstream {
			skippedSelected = true
			continue
		}
		result = append(result, pm)
	}

	return result
}

// processRequestBody 处理请求体：在构造上游请求的最后一刻忽略第一个 # 及其后缀得到真实上游模型名 + 过滤不支持的参数
func processRequestBody(body []byte, pm upstream.ProviderModel, aliasModel string) []byte {
	upstreamModel := upstream.BaseUpstreamModel(pm.Mapping.Upstream)
	excludeParams := pm.Provider.Config.ExcludeParams

	// 如果不需要任何处理，直接返回
	if upstreamModel == aliasModel && len(excludeParams) == 0 {
		return body
	}

	// 解析为通用 map
	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return body
	}

	// 替换模型名
	if upstreamModel != aliasModel {
		data["model"] = upstreamModel
	}

	// 过滤不支持的参数
	for _, param := range excludeParams {
		delete(data, param)
	}

	// 清理值为 null 或 "[undefined]" 的参数
	for key, value := range data {
		if value == nil {
			delete(data, key)
			continue
		}
		if str, ok := value.(string); ok && str == "[undefined]" {
			delete(data, key)
		}
	}

	newBody, err := json.Marshal(data)
	if err != nil {
		return body
	}

	return newBody
}

type proxyBodyProcessor func(body []byte, headers map[string]string, pm upstream.ProviderModel, aliasModel string) ([]byte, map[string]string)

func processJSONProxyBody(body []byte, headers map[string]string, pm upstream.ProviderModel, aliasModel string) ([]byte, map[string]string) {
	return processRequestBody(body, pm, aliasModel), headers
}

// handleNonStreamRequest 处理非流式请求
func (c *Controller) handleNonStreamRequest(ctx *gin.Context, providerModels []upstream.ProviderModel, body []byte, headers map[string]string, aliasModel string, reqTag string) {
	c.handleProxyRequest(ctx, providerModels, body, headers, aliasModel, reqTag, "/v1/chat/completions", "completions", processJSONProxyBody)
}

func (c *Controller) handleProxyRequest(ctx *gin.Context, providerModels []upstream.ProviderModel, body []byte, headers map[string]string, aliasModel string, reqTag string, upstreamPath string, operation string, processor proxyBodyProcessor) {
	startTime := time.Now()
	var lastErr error
	var triedProviders []string

	c.maybeLogBody("📥", reqTag, startTime, "request", body)

	// 限制最大尝试次数；若当前存在健康候选，则在同次请求中实时跳过已熔断基名的其余条目；
	// 若所有候选均已异常（兜底模式），则不跳过，按顺序逐条尝试，成功即恢复对应基名健康。
	maxAttempts := c.getMaxRetries()
	hasHealthyCandidate := false
	for _, pm := range providerModels {
		if c.getManager().IsModelHealthy(pm.Provider, pm.Mapping.Upstream) {
			hasHealthyCandidate = true
			break
		}
	}

	attempts := 0
	for _, pm := range providerModels {
		if attempts >= maxAttempts {
			break
		}
		// 检查客户端是否已断开连接，避免无意义的重试
		if ctx.Request.Context().Err() != nil {
			lastErr = ctx.Request.Context().Err()
			log_helper.Warning(fmt.Sprintf("🔌 %s[%s]%s %s client disconnected, stopping retries", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel))
			break
		}

		if hasHealthyCandidate && !c.getManager().IsModelHealthy(pm.Provider, pm.Mapping.Upstream) {
			log_helper.Info(fmt.Sprintf("⏭️ %s[%s]%s %s skip unhealthy base: %s/%s", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, pm.Provider.Config.Name, pm.Mapping.Upstream))
			continue
		}

		attemptIdx := attempts
		attempts++
		providerName := fmt.Sprintf("%s(%s)", pm.Provider.Config.Name, pm.Mapping.Upstream)
		triedProviders = append(triedProviders, providerName)
		// 本次尝试的详情日志标识，沿用成功日志的 #2(retry) 风格
		attemptTag := formatAttemptTag(attemptIdx)
		realUpstreamModel := upstream.BaseUpstreamModel(pm.Mapping.Upstream)

		reqBody, reqHeaders := processor(body, headers, pm, aliasModel)

		// 创建带超时的上下文（按模型单独配置优先，默认取供应商超时）
		reqCtx, cancel := context.WithTimeout(ctx.Request.Context(), pm.GetTimeout())
		resp, err := pm.Provider.ProxyRequest(reqCtx, "POST", upstreamPath, reqBody, reqHeaders)

		if err != nil {
			cancel()
			lastErr = err
			// 客户端取消不算上游失败
			if ctx.Request.Context().Err() != nil {
				log_helper.Warning(fmt.Sprintf("🔌 %s[%s]%s %s #%d %s %s client disconnected", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName))
				break
			}
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, err))
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()

		if err != nil {
			lastErr = err
			// 客户端取消不算上游失败
			if ctx.Request.Context().Err() != nil {
				log_helper.Warning(fmt.Sprintf("🔌 %s[%s]%s %s #%d %s %s client disconnected", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName))
				break
			}
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, err))
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		// 检查HTTP状态码 - 非200都视为失败
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("upstream returned status %d", resp.StatusCode)
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: status %d", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, resp.StatusCode))
			c.maybeLogBody("📤", reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), respBody)
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		// 成功响应 - 替换响应中的真实上游模型名为别名并标准化思考字段
		respBody = processResponseBody(respBody, realUpstreamModel, aliasModel)
		c.getManager().RecordSuccess(pm.Provider, aliasModel, pm.Mapping.Upstream)
		ctx.Data(resp.StatusCode, "application/json", respBody)
		// 响应已写入客户端后再输出日志，耗时为端到端总耗时；仅 completions 提取 usage
		var usage tokenUsage
		if upstreamPath == "/v1/chat/completions" {
			usage = extractTokenUsage(respBody)
		}
		log_helper.Info(fmt.Sprintf("✅ %s[%s]%s %s %s %s -> %s/%s", reqTag, formatDuration(time.Since(startTime)), formatTokenUsage(usage), aliasModel, attemptTag, operation, pm.Provider.Config.Name, pm.Mapping.Upstream))
		c.maybeLogBody("📤", reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), respBody)
		return
	}

	// 客户端已断开，输出唯一终态 ⛔ 并退出
	if ctx.Request.Context().Err() != nil {
		log_helper.Error(fmt.Sprintf("⛔ %s[%s]%s %s %s client disconnected, aborted, tried: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, operation, triedProviders))
		return
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("no healthy provider available")
	}

	// 所有供应商都失败，输出唯一终态 ⛔
	errMsg := fmt.Sprintf("all providers failed: %v", lastErr)
	log_helper.Error(fmt.Sprintf("⛔ %s[%s]%s %s %s all providers failed: %v, tried: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, operation, lastErr, triedProviders))
	c.maybeLogUpstreamError(reqTag, startTime, errMsg, triedProviders)
	c.sendError(ctx, http.StatusBadGateway, "upstream_error", errMsg)
}

// handleStreamRequest 处理流式请求
func (c *Controller) handleStreamRequest(ctx *gin.Context, providerModels []upstream.ProviderModel, body []byte, headers map[string]string, aliasModel string, reqTag string) {
	c.handleProxyStreamRequest(ctx, providerModels, body, headers, aliasModel, reqTag, "/v1/chat/completions", "stream", processJSONProxyBody, true)
}

func (c *Controller) handleProxyStreamRequest(ctx *gin.Context, providerModels []upstream.ProviderModel, body []byte, headers map[string]string, aliasModel string, reqTag string, upstreamPath string, operation string, processor proxyBodyProcessor, validateChatContent bool) {
	startTime := time.Now()
	var lastErr error
	var triedProviders []string

	c.maybeLogBody("📥", reqTag, startTime, "request", body)

	// 限制最大尝试次数；存在健康候选时实时跳过已熔断基名的其余条目；
	// 若全部异常（兜底模式），按顺序逐条尝试，成功即恢复对应基名健康。
	maxAttempts := c.getMaxRetries()
	hasHealthyCandidate := false
	for _, pm := range providerModels {
		if c.getManager().IsModelHealthy(pm.Provider, pm.Mapping.Upstream) {
			hasHealthyCandidate = true
			break
		}
	}

	attempts := 0
	for _, pm := range providerModels {
		if attempts >= maxAttempts {
			break
		}
		// 检查客户端是否已断开连接，避免无意义的重试
		if ctx.Request.Context().Err() != nil {
			lastErr = ctx.Request.Context().Err()
			log_helper.Warning(fmt.Sprintf("🔌 %s[%s]%s %s client disconnected, stopping retries", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel))
			break
		}

		if hasHealthyCandidate && !c.getManager().IsModelHealthy(pm.Provider, pm.Mapping.Upstream) {
			log_helper.Info(fmt.Sprintf("⏭️ %s[%s]%s %s skip unhealthy base: %s/%s", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, pm.Provider.Config.Name, pm.Mapping.Upstream))
			continue
		}

		attemptIdx := attempts
		attempts++
		providerName := fmt.Sprintf("%s(%s)", pm.Provider.Config.Name, pm.Mapping.Upstream)
		triedProviders = append(triedProviders, providerName)
		// 本次尝试的详情日志标识，沿用成功日志的 #2(retry) 风格
		attemptTag := formatAttemptTag(attemptIdx)
		realUpstreamModel := upstream.BaseUpstreamModel(pm.Mapping.Upstream)

		reqBody, reqHeaders := processor(body, headers, pm, aliasModel)

		// 首字节超时：仅覆盖"发起到首个有效 chunk"的时间，拿到后解除，后续流式读取不受限。
		// 用 WithCancel + AfterFunc 而非 WithTimeout：WithTimeout 的 deadline 无法事后解除，会切到正常的长流；
		// AfterFunc 到期才 cancel，首字节到达后 Stop 即可解除、ctx 保持存活、resp.Body 可继续读取。
		// 优先使用当前模型单独配置的超时时间，<=0 时回退使用供应商默认超时时间；超时为0表示不限。
		firstByteCtx, cancelFirstByte := context.WithCancel(ctx.Request.Context())
		var firstByteTimer *time.Timer
		timeoutSec := pm.GetTimeoutSeconds()
		if fbTimeout := time.Duration(timeoutSec) * time.Second; fbTimeout > 0 {
			firstByteTimer = time.AfterFunc(fbTimeout, cancelFirstByte)
		}
		firstByteTimedOut := func() bool { return firstByteCtx.Err() != nil && ctx.Request.Context().Err() == nil } // 子ctx已取消且父ctx存活=首字节超时（区别于客户端断开）
		releaseFirstByte := func() {                                                                                // 释放首字节超时资源（停计时器 + cancel ctx）
			if firstByteTimer != nil {
				firstByteTimer.Stop()
			}
			cancelFirstByte()
		}

		resp, err := pm.Provider.ProxyStreamRequest(firstByteCtx, upstreamPath, reqBody, reqHeaders)
		if err != nil {
			releaseFirstByte()
			// 首字节超时（非客户端断开）统一成 lastErr，复用下方 failover 逻辑
			if firstByteTimedOut() {
				lastErr = fmt.Errorf("first-byte timeout (%ds)", timeoutSec)
			} else {
				lastErr = err
			}
			// 客户端取消不算上游失败
			if ctx.Request.Context().Err() != nil {
				log_helper.Warning(fmt.Sprintf("🔌 %s[%s]%s %s #%d %s %s client disconnected", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName))
				break
			}
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, lastErr))
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		// 检查HTTP状态码 - 非200都视为失败
		if resp.StatusCode != http.StatusOK {
			releaseFirstByte()
			errBody := c.readBodyForDetailLog(resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream returned status %d", resp.StatusCode)
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: status %d", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, resp.StatusCode))
			c.maybeLogBody("📤", reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), errBody)
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		// 读取前几行，检测流内容中的错误（某些上游返回HTTP 200但流内容包含错误）
		// 错误可能在第一行或后续行中出现
		reader := bufio.NewReader(resp.Body)
		var bufferedLines [][]byte
		var streamErr error
		hasValidContent := false
		hasDone := false

		// 最多预读取x个数据行进行错误检测，检测成功会提前退出，不是每次都循环x次
		// 空行只是 SSE 事件分隔符，不计入预算（否则 include_usage 场景下空行会耗尽预算、
		// 读不到 [DONE]，空流检测被跳过）；另设总读取上限兜底
		for j, reads := 0, 0; j < 5 && reads < 32; reads++ {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				// 预读期间读取失败（未发 [DONE] 就 EOF/断流）且客户端仍在线，视为流已结束，
				// 让下方空流检测生效；客户端主动断开则不算，避免误记上游失败
				if ctx.Request.Context().Err() == nil {
					hasDone = true
				}
				// 首字节超时（ctx 被 cancel）会在这里表现为读取错误，跳出后由下方统一判定
				if err == io.EOF && len(line) > 0 {
					bufferedLines = append(bufferedLines, line)
					if detectErr := detectStreamError(line); detectErr != nil {
						streamErr = detectErr
					}
					// 末行带内容（无换行结尾）也算有效，避免正常单行响应被误判为空流
					if hasNonEmptyStreamContent(line) {
						hasValidContent = true
					}
				}
				break
			}
			bufferedLines = append(bufferedLines, line)

			// 空行不占用预读预算
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			j++

			// 检测错误
			if detectErr := detectStreamError(line); detectErr != nil {
				streamErr = detectErr
				break
			}

			// 记录是否遇到 [DONE]，流已结束，停止预读
			if bytes.Equal(bytes.TrimSpace(line), []byte("data: [DONE]")) {
				hasDone = true
				break
			}

			if !validateChatContent {
				break
			}

			// 如果遇到有实际内容的chunk（非空content/reasoning_content），说明流正常，停止预读
			if hasNonEmptyStreamContent(line) {
				hasValidContent = true
				break
			}
			// role行或空content行不算有效内容，继续预读下一行
		}

		// 首字节超时：预读期间一直没拿到有效 chunk 就被 timer 中断
		if firstByteTimedOut() {
			releaseFirstByte()
			resp.Body.Close()
			lastErr = fmt.Errorf("first-byte timeout (%ds)", timeoutSec)
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, lastErr))
			c.maybeLogStreamLines(reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), bufferedLines, realUpstreamModel, aliasModel)
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		if streamErr != nil {
			releaseFirstByte()
			resp.Body.Close()
			lastErr = streamErr
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, lastErr))
			c.maybeLogStreamLines(reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), bufferedLines, realUpstreamModel, aliasModel)
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		// 检测空流（HTTP 200但没有任何实际内容）
		if validateChatContent && hasDone && !hasValidContent {
			releaseFirstByte()
			resp.Body.Close()
			lastErr = fmt.Errorf("empty stream: no content generated")
			log_helper.Warning(fmt.Sprintf("❌ %s[%s]%s %s #%d %s %s failed: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attempts, operation, providerName, lastErr))
			c.maybeLogStreamLines(reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), bufferedLines, realUpstreamModel, aliasModel)
			c.getManager().RecordFailureWithPath(pm.Provider, aliasModel, pm.Mapping.Upstream, upstreamPath)
			continue
		}

		// 成功：首字节已到达，停止计时器（不要 cancel，resp.Body 仍绑定在 firstByteCtx 上需继续读取）
		if firstByteTimer != nil {
			firstByteTimer.Stop()
		}
		c.getManager().RecordSuccess(pm.Provider, aliasModel, pm.Mapping.Upstream)
		detailEnabled := c.configGetter.IsDetailLogEnabled()
		parseUsage := upstreamPath == "/v1/chat/completions"
		finalJSON, usage := c.streamResponseWithBufferedLines(ctx, resp, reader, bufferedLines, realUpstreamModel, aliasModel, detailEnabled, parseUsage)
		// 流转发已结束，释放首字节超时 ctx 资源（resp.Body 已由 streamResponseWithBufferedLines 内部关闭）
		cancelFirstByte()

		// 若传输中途客户端挂断：输出唯一终态 ⛔（不再误报 ✅）
		if ctx.Request.Context().Err() != nil {
			log_helper.Error(fmt.Sprintf("⛔ %s[%s]%s %s %s %s stream disconnected by client -> %s/%s", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, attemptTag, operation, pm.Provider.Config.Name, pm.Mapping.Upstream))
			c.maybeLogBody("📤", reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), finalJSON)
			return
		}

		// 真正成功完成流式传输：输出唯一终态 ✅，并记录总耗时与 token 统计
		log_helper.Info(fmt.Sprintf("✅ %s[%s]%s %s %s %s -> %s/%s", reqTag, formatDuration(time.Since(startTime)), formatTokenUsage(usage), aliasModel, attemptTag, operation, pm.Provider.Config.Name, pm.Mapping.Upstream))
		c.maybeLogBody("📤", reqTag, startTime, responseLogPrefix(aliasModel, attemptTag, operation, pm), finalJSON)
		return
	}

	// 首包前客户端已断开：输出唯一终态 ⛔ 并退出
	if ctx.Request.Context().Err() != nil {
		log_helper.Error(fmt.Sprintf("⛔ %s[%s]%s %s %s client disconnected, aborted, tried: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, operation, triedProviders))
		return
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("no healthy provider available")
	}

	// 所有供应商都失败，输出唯一终态 ⛔
	errMsg := fmt.Sprintf("all providers failed: %v", lastErr)
	log_helper.Error(fmt.Sprintf("⛔ %s[%s]%s %s %s all providers failed: %v, tried: %v", reqTag, formatDuration(time.Since(startTime)), emptyTokenTag, aliasModel, operation, lastErr, triedProviders))
	c.maybeLogUpstreamError(reqTag, startTime, errMsg, triedProviders)
	c.sendError(ctx, http.StatusBadGateway, "upstream_error", errMsg)
}

func validateImageEditMultipart(body []byte, contentType string) (string, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/form-data") {
		return "", fmt.Errorf("invalid multipart content type")
	}

	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var modelValue string
	hasPrompt := false
	hasImage := false

	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		name := part.FormName()
		valueBytes, _ := io.ReadAll(part)
		value := strings.TrimSpace(string(valueBytes))
		switch name {
		case "model":
			modelValue = value
		case "prompt":
			hasPrompt = value != ""
		case "image", "image[]":
			hasImage = true
		}
	}

	if modelValue == "" {
		return "", fmt.Errorf("model is required")
	}
	if !hasPrompt {
		return "", fmt.Errorf("prompt is required")
	}
	if !hasImage {
		return "", fmt.Errorf("image is required")
	}

	return modelValue, nil
}

func multipartHasStream(body []byte, contentType string) bool {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/form-data") {
		return false
	}

	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false
		}
		if part.FormName() != "stream" {
			continue
		}
		valueBytes, _ := io.ReadAll(part)
		return strings.EqualFold(strings.TrimSpace(string(valueBytes)), "true")
	}
	return false
}

func processMultipartProxyBody(body []byte, headers map[string]string, pm upstream.ProviderModel, aliasModel string, contentType string) ([]byte, map[string]string) {
	upstreamModel := upstream.BaseUpstreamModel(pm.Mapping.Upstream)
	excludeParams := pm.Provider.Config.ExcludeParams
	if upstreamModel == aliasModel && len(excludeParams) == 0 {
		return body, headers
	}

	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/form-data") {
		return body, headers
	}

	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	excluded := make(map[string]struct{}, len(excludeParams))
	for _, param := range excludeParams {
		excluded[param] = struct{}{}
	}

	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return body, headers
		}

		name := part.FormName()
		if _, ok := excluded[name]; ok {
			continue
		}

		partBody, err := io.ReadAll(part)
		if err != nil {
			return body, headers
		}

		if part.FileName() == "" {
			value := string(partBody)
			trimmedValue := strings.TrimSpace(value)
			if trimmedValue == "" || trimmedValue == "[undefined]" || trimmedValue == "null" {
				continue
			}
			if name == "model" {
				value = upstreamModel
			}
			if err := writer.WriteField(name, value); err != nil {
				return body, headers
			}
			continue
		}

		newPart, err := writer.CreatePart(part.Header)
		if err != nil {
			return body, headers
		}
		if _, err := newPart.Write(partBody); err != nil {
			return body, headers
		}
	}

	if err := writer.Close(); err != nil {
		return body, headers
	}

	newHeaders := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		newHeaders[k] = v
	}
	newHeaders["Content-Type"] = writer.FormDataContentType()
	return buf.Bytes(), newHeaders
}

// replaceModelInResponse 替换响应中的模型名为别名
func replaceModelInResponse(body []byte, upstreamModel, aliasModel string) []byte {
	if upstreamModel == aliasModel {
		return body
	}
	return bytes.ReplaceAll(body, []byte(`"model":"`+upstreamModel+`"`), []byte(`"model":"`+aliasModel+`"`))
}

// replaceModelInStreamLine 替换流式响应行中的模型名
func replaceModelInStreamLine(line []byte, upstreamModel, aliasModel string) []byte {
	if upstreamModel == aliasModel {
		return line
	}
	return bytes.ReplaceAll(line, []byte(`"model":"`+upstreamModel+`"`), []byte(`"model":"`+aliasModel+`"`))
}

// standardizeReasoning 将非标准的思考字段（如 Ollama 的 reasoning 或某些实现的 reason）转换为标准的 reasoning_content
func standardizeReasoning(body []byte) []byte {
	if bytes.Contains(body, []byte(`"reasoning":`)) {
		body = bytes.ReplaceAll(body, []byte(`"reasoning":`), []byte(`"reasoning_content":`))
	}
	if bytes.Contains(body, []byte(`"reasoning" :`)) {
		body = bytes.ReplaceAll(body, []byte(`"reasoning" :`), []byte(`"reasoning_content" :`))
	}
	// 注意："finish_reason" 前缀为 finish_，其键开头是下划线而非引号，因此不会被 `"reason":` 误替换
	if bytes.Contains(body, []byte(`"reason":`)) {
		body = bytes.ReplaceAll(body, []byte(`"reason":`), []byte(`"reasoning_content":`))
	}
	if bytes.Contains(body, []byte(`"reason" :`)) {
		body = bytes.ReplaceAll(body, []byte(`"reason" :`), []byte(`"reasoning_content" :`))
	}
	return body
}

// processResponseBody 处理非流式响应体：替换模型名为别名，并标准化思考字段
func processResponseBody(body []byte, upstreamModel, aliasModel string) []byte {
	body = replaceModelInResponse(body, upstreamModel, aliasModel)
	body = standardizeReasoning(body)
	return body
}

// processStreamLine 处理流式响应行：替换模型名为别名，并标准化思考字段
func processStreamLine(line []byte, upstreamModel, aliasModel string) []byte {
	line = replaceModelInStreamLine(line, upstreamModel, aliasModel)
	line = standardizeReasoning(line)
	return line
}

// streamResponse 流式传输响应
func (c *Controller) streamResponse(ctx *gin.Context, resp *http.Response, upstreamModel, aliasModel string) {
	defer resp.Body.Close()

	flusher, ok := ctx.Writer.(http.Flusher)
	if !ok {
		c.sendError(ctx, http.StatusInternalServerError, "server_error", "streaming not supported")
		return
	}

	ctx.Header("Content-Type", "text/event-stream")
	ctx.Header("Cache-Control", "no-cache")
	ctx.Header("Connection", "keep-alive")
	ctx.Header("Transfer-Encoding", "chunked")

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break
		}

		// 替换模型名并标准化思考字段
		line = processStreamLine(line, upstreamModel, aliasModel)

		// 写入响应
		if _, writeErr := ctx.Writer.Write(line); writeErr != nil {
			break
		}
		flusher.Flush()

		// 检查是否是结束标记
		if strings.TrimSpace(string(line)) == "data: [DONE]" {
			break
		}
	}
}

// Models 处理 /v1/models 请求
func (c *Controller) Models(ctx *gin.Context) {
	allModels := c.getManager().GetAllModels()
	keyCfg, hasKey := middleware.GetAuthAPIKey(ctx)

	models := make([]string, 0, len(allModels))
	for _, m := range allModels {
		if hasKey && !keyCfg.CanAccessModel(m) {
			continue
		}
		models = append(models, m)
	}
	sort.Strings(models)

	response := model.ModelsResponse{
		Object: "list",
		Data:   make([]model.ModelInfo, 0, len(models)),
	}

	created := model.GetCreatedTimestamp()
	for _, m := range models {
		response.Data = append(response.Data, model.ModelInfo{
			ID:      m,
			Object:  "model",
			Created: created,
			OwnedBy: "organization-owner",
		})
	}

	ctx.JSON(http.StatusOK, response)
}

// GetModel 处理 /v1/models/:model 请求
func (c *Controller) GetModel(ctx *gin.Context) {
	modelID := ctx.Param("model")
	if !c.checkModelAccess(ctx, modelID, "", "") {
		return
	}

	models := c.getManager().GetAllModels()

	for _, m := range models {
		if m == modelID {
			ctx.JSON(http.StatusOK, model.ModelInfo{
				ID:      m,
				Object:  "model",
				Created: model.GetCreatedTimestamp(),
				OwnedBy: "organization-owner",
			})
			return
		}
	}

	c.sendError(ctx, http.StatusNotFound, "not_found_error", fmt.Sprintf("model %s not found", modelID))
}

// Stats 返回供应商状态统计
func (c *Controller) Stats(ctx *gin.Context) {
	stats := c.getManager().GetStats()
	ctx.JSON(http.StatusOK, gin.H{
		"providers": stats,
	})
}

// detectStreamError 检测流内容中的错误（OpenAI标准错误格式）
// 某些上游（如Gemini）返回HTTP 200但在流内容中包含错误
func detectStreamError(line []byte) error {
	// 快速检测：如果不包含 "error" 关键字，直接返回
	if !bytes.Contains(line, []byte(`"error"`)) {
		return nil
	}

	// 移除 SSE 前缀 "data: "
	data := streamLinePayload(line)

	// 跳过空行和结束标记
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return nil
	}

	// 尝试解析JSON，检测error字段
	var resp map[string]interface{}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil // 解析失败不视为错误，可能是正常的流数据
	}

	// 检测 error 字段（可能是对象或字符串）
	if errField, exists := resp["error"]; exists && errField != nil {
		switch e := errField.(type) {
		case string:
			return fmt.Errorf("stream error: %s", e)
		case map[string]interface{}:
			msg := "upstream error"
			if m, ok := e["message"].(string); ok && m != "" {
				msg = m
			}
			code := e["code"]
			return fmt.Errorf("stream error: %s (code: %v)", msg, code)
		default:
			return fmt.Errorf("stream error: %v", errField)
		}
	}

	return nil
}

// hasNonEmptyStreamContent 检测流数据chunk是否包含非空的实际内容
// 返回 true：content/reasoning_content/reasoning/reason 非空
// 返回 false：只有 role（首条角色声明）、content 为空字符串、或无内容字段
func hasNonEmptyStreamContent(line []byte) bool {
	// 检查 "content" 字段：非空才有效（空字符串 "" 紧跟 "，非空首字符不可能是 "）
	if contentIdx := bytes.Index(line, []byte(`"content":"`)); contentIdx != -1 {
		contentStart := contentIdx + len(`"content":"`)
		if contentStart < len(line) && line[contentStart] != '"' {
			return true
		}
	}

	// 检查 "reasoning_content" 字段：非空才有效
	if reasoningIdx := bytes.Index(line, []byte(`"reasoning_content":"`)); reasoningIdx != -1 {
		reasoningStart := reasoningIdx + len(`"reasoning_content":"`)
		if reasoningStart < len(line) && line[reasoningStart] != '"' {
			return true
		}
	}

	// 检查 "reasoning" 字段（如 Ollama 等上游）：非空才有效
	if reasoningIdx := bytes.Index(line, []byte(`"reasoning":"`)); reasoningIdx != -1 {
		reasoningStart := reasoningIdx + len(`"reasoning":"`)
		if reasoningStart < len(line) && line[reasoningStart] != '"' {
			return true
		}
	}

	// 纯工具调用流也是有效内容，否则工具调用流会被当成空流而误触 failover
	if bytes.Contains(line, []byte(`"tool_calls":`)) || bytes.Contains(line, []byte(`"function_call":`)) {
		return true
	}

	// 检查 "reason" 字段：非空才有效（确保前面不是下划线，避免误判 finish_reason）
	if reasonIdx := bytes.Index(line, []byte(`"reason":"`)); reasonIdx != -1 {
		if reasonIdx == 0 || line[reasonIdx-1] != '_' {
			reasonStart := reasonIdx + len(`"reason":"`)
			if reasonStart < len(line) && line[reasonStart] != '"' {
				return true
			}
		}
	}

	return false
}

// streamResponseWithBufferedLines 流式传输响应（包含已缓冲的行）
// detailEnabled 为 true 时，在转发的同时收集 SSE chunk，结束后返回拼装出的最终 JSON 供详情日志打印；
// parseUsage 为 true（仅 completions）时零额外开销地捕获尾部 chunk 返回的 token usage。
func (c *Controller) streamResponseWithBufferedLines(ctx *gin.Context, resp *http.Response, reader *bufio.Reader, bufferedLines [][]byte, upstreamModel, aliasModel string, detailEnabled, parseUsage bool) ([]byte, tokenUsage) {
	defer resp.Body.Close()

	// collect 仅在详情日志开启时提取 SSE data: 后的负载；空行/[DONE] 等非 JSON
	// 由 assembleStreamFinalJSON 统一用 json.Valid 过滤，这里不做判断。
	var collected [][]byte
	var usage tokenUsage
	collect := func(line []byte) {
		if parseUsage {
			mergeTokenUsage(&usage, extractTokenUsage(line))
		}
		if !detailEnabled {
			return
		}
		collected = append(collected, streamLinePayload(line))
	}

	flusher, ok := ctx.Writer.(http.Flusher)
	if !ok {
		c.sendError(ctx, http.StatusInternalServerError, "server_error", "streaming not supported")
		return assembleStreamFinalJSON(collected), usage
	}

	ctx.Header("Content-Type", "text/event-stream")
	ctx.Header("Cache-Control", "no-cache")
	ctx.Header("Connection", "keep-alive")
	ctx.Header("Transfer-Encoding", "chunked")

	// 先写入已缓冲的行
	for _, line := range bufferedLines {
		// 替换模型名并标准化思考字段
		line = processStreamLine(line, upstreamModel, aliasModel)
		collect(line)
		if _, writeErr := ctx.Writer.Write(line); writeErr != nil {
			return assembleStreamFinalJSON(collected), usage
		}
		flusher.Flush()

		// 检查是否是结束标记
		if strings.TrimSpace(string(line)) == "data: [DONE]" {
			return assembleStreamFinalJSON(collected), usage
		}
	}

	// 继续读取剩余内容
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if parseUsage && err == io.EOF && len(line) > 0 {
				mergeTokenUsage(&usage, extractTokenUsage(line))
			}
			break
		}

		// 替换模型名并标准化思考字段
		line = processStreamLine(line, upstreamModel, aliasModel)
		collect(line)

		// 写入响应
		if _, writeErr := ctx.Writer.Write(line); writeErr != nil {
			break
		}
		flusher.Flush()

		// 检查是否是结束标记
		if strings.TrimSpace(string(line)) == "data: [DONE]" {
			break
		}
	}

	return assembleStreamFinalJSON(collected), usage
}

// assembleStreamFinalJSON 将收集到的 SSE chunk 原样拼成 JSON 数组 [json, json, ...]，
// 供详情日志在请求结束时一次性打印所有片段。跳过空行/[DONE] 等非 JSON 行。
func assembleStreamFinalJSON(chunks [][]byte) []byte {
	if len(chunks) == 0 {
		return nil
	}
	arr := make([]json.RawMessage, 0, len(chunks))
	for _, raw := range chunks {
		if len(raw) == 0 || !json.Valid(raw) {
			continue
		}
		arr = append(arr, json.RawMessage(raw))
	}
	if len(arr) == 0 {
		return []byte("[]")
	}
	wrapped, err := json.Marshal(arr)
	if err != nil {
		return nil
	}
	return wrapped
}

// checkModelAccess 检查当前请求的 API Key 是否有权访问指定模型
func (c *Controller) checkModelAccess(ctx *gin.Context, modelName, reqTag, operation string) bool {
	keyCfg, hasKey := middleware.GetAuthAPIKey(ctx)
	if !hasKey || keyCfg.CanAccessModel(modelName) {
		return true
	}

	if reqTag != "" {
		opSegment := ""
		if operation != "" {
			opSegment = " " + operation
		}
		log_helper.Warning(fmt.Sprintf("🚫 %s[     0ms]%s %s%s access denied", reqTag, emptyTokenTag, modelName, opSegment))
	}

	code := "model_not_allowed"
	ctx.JSON(http.StatusForbidden, model.NewOpenAIError(
		fmt.Sprintf("API key does not have access to model: %s", modelName),
		"permission_error",
		&code,
	))
	return false
}

// sendError 发送 OpenAI 格式的错误响应
func (c *Controller) sendError(ctx *gin.Context, statusCode int, errType, message string) {
	ctx.JSON(statusCode, model.NewOpenAIError(message, errType, nil))
}
