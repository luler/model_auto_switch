package bin

import (
	"context"
	"gin_base/app/appconfig"
	"gin_base/app/controller/admin"
	"gin_base/app/middleware"
	"gin_base/app/service/upstream"
	"gin_base/route"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mitchellh/mapstructure"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func ServeCommand() *cobra.Command {

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "启动Gin服务",
		Run: func(cmd *cobra.Command, args []string) {
			StartServer()
		},
	}

	return cmd
}

// StartServer 开启gin服务
func StartServer() {
	gin.SetMode(os.Getenv(gin.EnvGinMode))

	engine := gin.Default()
	engine.Delims("{[", "]}")

	// 检查 templates 目录是否存在
	if _, err := os.Stat("templates"); err == nil {
		engine.LoadHTMLGlob("templates/*")
	}

	// 初始化中间件
	middleware.InitMiddleware(engine)

	// 初始化路由
	route.InitRouter(engine)

	// 初始化 OpenAI 代理
	adminCtrl := initOpenAIProxy(engine)

	// 自定义端口
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	port = ":" + port

	// 创建 HTTP 服务器
	srv := &http.Server{
		Addr:    port,
		Handler: engine,
	}

	// 启动服务器（非阻塞）
	go func() {
		logrus.Infof("Server starting on port %s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logrus.Fatalf("Server failed to start: %v", err)
		}
	}()

	// 等待中断信号
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logrus.Info("Shutting down server...")

	// 先优雅关闭 HTTP 服务器，等待在途请求完成后再落盘统计与秘钥使用时间
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logrus.Errorf("Server forced to shutdown: %v", err)
	}

	// 停止后台持久化任务并停止当前生效的 Manager
	if adminCtrl != nil {
		adminCtrl.Stop()
		logrus.Info("Manager & key usage persistence stopped")
	}

	logrus.Info("Server exited")
}

// initOpenAIProxy 初始化 OpenAI 代理服务
func initOpenAIProxy(engine *gin.Engine) *admin.AdminController {
	config := loadOpenAIProxyConfig()
	if config == nil || len(config.Providers) == 0 {
		logrus.Warn("OpenAI proxy not configured, skipping")
		return nil
	}
	if err := upstream.ValidateProviderConfigs(config.Providers); err != nil {
		logrus.Fatalf("Invalid OpenAI proxy config: %v", err)
	}

	// 创建管理器配置
	mgrConfig := upstream.ManagerConfig{
		MaxFailures:           config.MaxFailures,
		RecoveryInterval:      time.Duration(config.RecoveryInterval) * time.Second,
		RecoveryBackoffFactor: config.RecoveryBackoffFactor,
		RecoveryMaxInterval:   time.Duration(config.RecoveryMaxInterval) * time.Second,
		HealthCheckPeriod:     time.Duration(config.HealthCheckPeriod) * time.Second,
	}

	if mgrConfig.MaxFailures <= 0 {
		mgrConfig.MaxFailures = 3
	}
	if mgrConfig.RecoveryInterval <= 0 {
		mgrConfig.RecoveryInterval = 30 * time.Second
	}
	if mgrConfig.RecoveryBackoffFactor <= 0 {
		mgrConfig.RecoveryBackoffFactor = 2.0
	}
	if mgrConfig.RecoveryMaxInterval <= 0 {
		mgrConfig.RecoveryMaxInterval = 3600 * time.Second
	}
	if mgrConfig.HealthCheckPeriod <= 0 {
		mgrConfig.HealthCheckPeriod = 60 * time.Second
	}

	manager := upstream.NewManager(config.Providers, mgrConfig)
	if err := manager.LoadStatsFromFile(); err != nil {
		logrus.Warnf("Failed to load model stats snapshot: %v", err)
	}
	manager.StartBackgroundWorkers()

	// 初始化路由并保留 adminCtrl 用于优雅关闭时刷盘和停止最新 Manager
	adminCtrl := route.InitOpenAIRouter(engine, manager, config.APIKeys, config.AdminKey, config.MaxRetries)

	logrus.Infof("OpenAI proxy initialized with %d providers (max_retries: %d)", len(config.Providers), config.MaxRetries)
	for _, p := range config.Providers {
		logrus.Infof("  - %s:", p.Name)
		for _, mm := range p.ModelMappings {
			alias := mm.Alias
			if alias == "" {
				alias = mm.Upstream
			}
			logrus.Infof("      %s -> %s (priority: %d, weight: %d)", alias, mm.Upstream, mm.Priority, mm.Weight)
		}
	}

	return adminCtrl
}

// loadOpenAIProxyConfig 加载 OpenAI 代理配置
func loadOpenAIProxyConfig() *appconfig.OpenAIProxyConfig {
	v := viper.New()
	v.SetConfigName("openai_proxy")
	v.SetConfigType("yaml")
	v.AddConfigPath("./app/appconfig")
	v.AddConfigPath(".")

	v.SetEnvPrefix("OPENAI_PROXY")
	v.AutomaticEnv()

	if err := v.ReadInConfig(); err != nil {
		configPath := filepath.Join("app", "appconfig", "openai_proxy.yaml")
		v.SetConfigFile(configPath)
		if err := v.ReadInConfig(); err != nil {
			logrus.Warnf("Failed to read openai_proxy config: %v", err)
			return nil
		}
	}

	var config appconfig.OpenAIProxyConfig
	decodeHook := mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
		appconfig.APIKeyDecodeHookFunc(),
	)
	if err := v.Unmarshal(&config, viper.DecodeHook(decodeHook)); err != nil {
		logrus.Errorf("Failed to unmarshal openai_proxy config: %v", err)
		return nil
	}
	for i := range config.APIKeys {
		config.APIKeys[i].Normalize()
	}

	return &config
}
