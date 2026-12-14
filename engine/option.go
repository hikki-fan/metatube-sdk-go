package engine

import (
	"time"

	mt "github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
)

type Option func(*Engine)

func WithEngineName(name string) Option {
	return func(e *Engine) {
		e.name = name
	}
}

func WithRequestTimeout(timeout time.Duration) Option {
	return func(e *Engine) {
		e.timeout = timeout
	}
}

func WithActorProviderConfig(name string, config mt.Config) Option {
	return func(e *Engine) {
		e.actorProviderConfigs.Set(name, config)
	}
}

func WithMovieProviderConfig(name string, config mt.Config) Option {
	return func(e *Engine) {
		e.movieProviderConfigs.Set(name, config)
	}
}

// WithJavDBSessionRecovery 配置 JavDB 与 JavDBActor 共享会话协调器的远程联动与预算参数。
func WithJavDBSessionRecovery(cfg javdb.SessionRecoveryConfig) Option {
	return func(e *Engine) {
		e.javdbSessionConfig = cfg
		e.javdbSessionConfigSet = true
		e.javdbSessionConfigErr = nil
	}
}

// WithJavDBSessionRecoveryConfigError 注入前置环境变量解析发现的配置错误，
// 使 Engine 仅记录脱敏错误日志并降级关闭远程联动（回调接口返回 503 configuration_error），不阻断启动。
func WithJavDBSessionRecoveryConfigError(err error) Option {
	return func(e *Engine) {
		e.javdbSessionConfigSet = true
		e.javdbSessionConfigErr = err
	}
}
