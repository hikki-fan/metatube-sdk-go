package engine

import (
	"errors"
	"log"
	"os"

	"github.com/metatube-community/metatube-sdk-go/common/fetch"
	"github.com/metatube-community/metatube-sdk-go/internal/envconfig"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/javdb"
)

func (e *Engine) init() *Engine {
	e.initLogger()
	e.initFetcher()
	e.initActorProviders()
	e.initMovieProviders()
	e.initJavDBSessionRecovery()
	return e
}

func (e *Engine) initLogger() {
	e.logger = log.New(os.Stdout, "[ENGINE]\u0020", log.LstdFlags|log.Llongfile)
}

func (e *Engine) initFetcher() {
	e.fetcher = fetch.Default(&fetch.Config{Timeout: e.timeout})
}

// initActorProviders initializes actor providers.
func (e *Engine) initActorProviders() {
	for name, factory := range mt.RangeActorFactory {
		provider := factory()

		if s, ok := provider.(mt.RequestTimeoutSetter); ok {
			s.SetRequestTimeout(e.timeout /* global timeout */)
		}

		if config, hasConfig := e.actorProviderConfigs.Get(name); hasConfig {
			e.applyProviderConfig("actor", provider, config)
		}

		if provider.Priority() <= 0 {
			e.logger.Printf("Disable actor provider: %s", provider.Name())
			continue
		}

		// Add actor provider by name.
		e.actorProviders.Set(name, provider)
		// Add actor provider by host.
		host := provider.URL().Hostname()
		e.actorHostProviders.Set(host,
			append(e.actorHostProviders.
				GetOrDefault(host, nil), provider))
	}
}

// initMovieProviders initializes movie providers.
func (e *Engine) initMovieProviders() {
	for name, factory := range mt.RangeMovieFactory {
		provider := factory()

		if s, ok := provider.(mt.RequestTimeoutSetter); ok {
			s.SetRequestTimeout(e.timeout /* global timeout */)
		}

		if config, hasConfig := e.movieProviderConfigs.Get(name); hasConfig {
			e.applyProviderConfig("movie", provider, config)
		}

		if provider.Priority() <= 0 {
			e.logger.Printf("Disable movie provider: %s", provider.Name())
			continue
		}

		// Add movie provider by name.
		e.movieProviders.Set(name, provider)
		// Add movie provider by host.
		host := provider.URL().Hostname()
		e.movieHostProviders.Set(host,
			append(e.movieHostProviders.
				GetOrDefault(host, nil), provider))
	}
}

func (e *Engine) applyProviderConfig(providerType string, provider mt.Provider, config mt.Config) {
	const (
		proxyConfigKey    = "proxy"
		priorityConfigKey = "priority"
		timeoutConfigKey  = "timeout"
	)

	// Apply overridden priority.
	if config.Has(priorityConfigKey) {
		if v, err := config.GetFloat64(priorityConfigKey); err == nil {
			e.logger.Printf("Override %s provider priority: %s=%.2f", providerType, provider.Name(), v)
			provider.SetPriority(v)
		}
	}

	// Apply overridden proxy.
	if s, ok := provider.(mt.ProxySetter); ok && config.Has(proxyConfigKey) {
		if v, err := config.GetString(proxyConfigKey); err == nil {
			if err := s.SetProxy(v); err != nil {
				e.logger.Fatalf("Set proxy for %s provider '%s' error: %v", providerType, provider.Name(), v)
			}
			e.logger.Printf("Override %s provider proxy: %s=%s", providerType, provider.Name(), v)
		}
	}

	// Apply request timeout.
	if s, ok := provider.(mt.RequestTimeoutSetter); ok && config.Has(timeoutConfigKey) {
		if v, err := config.GetDuration(timeoutConfigKey); err == nil {
			e.logger.Printf("Override %s provider request timeout: %s=%s", providerType, provider.Name(), v)
			s.SetRequestTimeout(v)
		}
	}

	// Apply full config.
	if s, ok := provider.(mt.ConfigSetter); ok {
		if err := s.SetConfig(config); err != nil {
			e.logger.Fatalf("Set %s provider config for %s: %v", providerType, provider.Name(), err)
		}
	}
}

type javdbSessionCoordinatorBinder interface {
	javdb.SessionTarget
	SetSessionCoordinator(*javdb.SessionCoordinator)
}

func (e *Engine) initJavDBSessionRecovery() {
	var targets []javdbSessionCoordinatorBinder
	if movieProvider, ok := e.movieProviders.Get(javdb.Name); ok {
		if target, ok := movieProvider.(javdbSessionCoordinatorBinder); ok {
			targets = append(targets, target)
		}
	}
	if actorProvider, ok := e.actorProviders.Get(javdb.ActorProviderName); ok {
		if target, ok := actorProvider.(javdbSessionCoordinatorBinder); ok {
			targets = append(targets, target)
		}
	}

	bindTargets := func(coord *javdb.SessionCoordinator) error {
		for _, t := range targets {
			if err := coord.Register(t); err != nil {
				return err
			}
		}
		for _, t := range targets {
			t.SetSessionCoordinator(coord)
		}
		return nil
	}

	fallbackLocalCoordinator := func() {
		localCoord, err := javdb.NewSessionCoordinator(javdb.SessionRecoveryConfig{
			RecoveryWait:   e.javdbSessionConfig.RecoveryWait,
			RecoveryBudget: e.javdbSessionConfig.RecoveryBudget,
		})
		if err != nil {
			return
		}
		if err := bindTargets(localCoord); err != nil {
			localCoord.Close()
			e.logger.Printf("JavDB local session coordinator binding skipped: %s", sanitizeJavDBConfigError(err))
			return
		}
		e.javdbSessionCoordinator = localCoord
	}

	if e.javdbSessionConfigErr != nil {
		e.logger.Printf("JavDB remote session recovery disabled due to configuration error: %s", sanitizeJavDBConfigError(e.javdbSessionConfigErr))
		e.javdbSessionStatus = JavDBSessionRecoveryConfigError
		fallbackLocalCoordinator()
		return
	}

	coord, err := javdb.NewSessionCoordinator(e.javdbSessionConfig)
	if err != nil {
		e.logger.Printf("JavDB remote session recovery disabled due to configuration error: %s", sanitizeJavDBConfigError(err))
		e.javdbSessionStatus = JavDBSessionRecoveryConfigError
		fallbackLocalCoordinator()
		return
	}

	if err := bindTargets(coord); err != nil {
		e.logger.Printf("JavDB session recovery disabled due to target binding conflict: %s", sanitizeJavDBConfigError(err))
		remoteRequested := coord.Enabled()
		coord.Close()
		e.javdbSessionCoordinator = nil
		if remoteRequested {
			e.javdbSessionStatus = JavDBSessionRecoveryConfigError
		} else {
			e.javdbSessionStatus = JavDBSessionRecoveryDisabled
		}
		return
	}

	e.javdbSessionCoordinator = coord
	if coord.Enabled() {
		e.javdbSessionStatus = JavDBSessionRecoveryEnabled
	} else {
		e.javdbSessionStatus = JavDBSessionRecoveryDisabled
	}
}

func sanitizeJavDBConfigError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, envconfig.ErrJavDBSessionConfigInvalid):
		return err.Error()
	case errors.Is(err, javdb.ErrSessionConfigInvalid):
		return err.Error()
	case errors.Is(err, javdb.ErrSessionBindingMismatch):
		return javdb.ErrSessionBindingMismatch.Error()
	default:
		return "invalid session recovery configuration"
	}
}
