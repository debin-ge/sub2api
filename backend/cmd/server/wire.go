//go:build wireinject
// +build wireinject

package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/google/wire"
	"github.com/redis/go-redis/v9"
)

type AppLifecycle struct {
	// StopBackground stops periodic schedulers and queue consumers immediately when
	// a retiring worker begins draining, while keeping request-serving dependencies
	// (DB, Redis, usage/billing worker pools, audit sinks) alive until all streams end.
	StopBackground func()
	Cleanup        func()
}

type Application struct {
	Server        *http.Server
	PromptAudit   *securityaudit.PromptService
	PluginManager *service.PluginManager
	// Concurrency 供优雅关闭归还本进程仍持有的并发槽位。
	Concurrency *service.ConcurrencyService
	Lifecycle   *AppLifecycle
	Cleanup     func()
}

type cleanupFactory func(radarRunner *service.RadarRunner) *AppLifecycle

type radarFetchersConstructor func(cfg *config.Config) ([]service.RadarFetcher, error)

type radarQuotaAggregatorConstructor func() (*service.RadarQuotaAggregator, error)

type radarRunnerConstructor func(
	cfg *config.Config,
	repo service.RadarCacheRepository,
	fetchers []service.RadarFetcher,
	quotaAggregator *service.RadarQuotaAggregator,
	runtimeGate service.RadarRuntimeSettingReader,
) (*service.RadarRunner, error)

func initializeApplication(buildInfo handler.BuildInfo) (*Application, error) {
	wire.Build(
		// Infrastructure layer ProviderSets
		config.ProviderSet,

		// Business layer ProviderSets
		repository.ProviderSet,
		service.ProviderSet,
		securityaudit.ProviderSet,
		payment.ProviderSet,
		middleware.ProviderSet,
		handler.ProviderSet,

		// Server layer ProviderSet
		server.ProviderSet,

		// Privacy client factory for OpenAI training opt-out
		providePrivacyClientFactory,

		// BuildInfo provider
		provideServiceBuildInfo,
		providePluginHostInfo,

		// Lifecycle and cleanup factory provider
		provideCleanup,
		provideRadarQuotaAggregatorConstructor,
		provideRadarFetchersConstructor,
		provideRadarRuntimeSettingReader,

		// Final application provider. Radar remains the final fallible constructor
		// so failures can roll back all previously started dependencies.
		provideApplication,
	)
	return nil, nil
}

func providePrivacyClientFactory() service.PrivacyClientFactory {
	return repository.CreatePrivacyReqClient
}

func provideServiceBuildInfo(buildInfo handler.BuildInfo) service.BuildInfo {
	return service.BuildInfo{
		Version:   buildInfo.Version,
		BuildType: buildInfo.BuildType,
	}
}

func provideRadarQuotaAggregatorConstructor(
	accountRepo service.AccountRepository,
	usageReader service.RadarUsageSnapshotReader,
	batchReader service.RadarQuotaBatchReader,
	cacheRepo service.RadarCacheRepository,
	cfg *config.Config,
) radarQuotaAggregatorConstructor {
	return func() (*service.RadarQuotaAggregator, error) {
		return service.ProvideRadarQuotaAggregator(accountRepo, usageReader, batchReader, cacheRepo, cfg)
	}
}

func provideRadarRuntimeSettingReader(settingService *service.SettingService) service.RadarRuntimeSettingReader {
	return settingService
}

func provideRadarFetchersConstructor(modelCatalog *service.ModelCatalogService) radarFetchersConstructor {
	return func(cfg *config.Config) ([]service.RadarFetcher, error) {
		return service.NewRadarFetchers(cfg, modelCatalog)
	}
}

func provideApplication(
	httpServer *http.Server,
	promptAudit *securityaudit.PromptService,
	pluginManager *service.PluginManager,
	concurrencyService *service.ConcurrencyService,
	cfg *config.Config,
	radarRepo service.RadarCacheRepository,
	runtimeGate service.RadarRuntimeSettingReader,
	radarAdminController *service.RadarAdminController,
	newCleanup cleanupFactory,
	newQuotaAggregator radarQuotaAggregatorConstructor,
	newFetchers radarFetchersConstructor,
) (*Application, error) {
	return provideApplicationWithRadarConstructors(
		httpServer,
		promptAudit,
		pluginManager,
		concurrencyService,
		cfg,
		radarRepo,
		runtimeGate,
		radarAdminController,
		newCleanup,
		newQuotaAggregator,
		newFetchers,
		service.NewRadarRunner,
	)
}

func provideApplicationWithRadarConstructors(
	httpServer *http.Server,
	promptAudit *securityaudit.PromptService,
	pluginManager *service.PluginManager,
	concurrencyService *service.ConcurrencyService,
	cfg *config.Config,
	radarRepo service.RadarCacheRepository,
	runtimeGate service.RadarRuntimeSettingReader,
	radarAdminController *service.RadarAdminController,
	newCleanup cleanupFactory,
	newQuotaAggregator radarQuotaAggregatorConstructor,
	newFetchers radarFetchersConstructor,
	newRunner radarRunnerConstructor,
) (*Application, error) {
	quotaAggregator, err := newQuotaAggregator()
	if err != nil {
		newCleanup(nil).Cleanup()
		return nil, err
	}

	fetchers, err := newFetchers(cfg)
	if err != nil {
		newCleanup(nil).Cleanup()
		return nil, err
	}

	radarRunner, err := newRunner(cfg, radarRepo, fetchers, quotaAggregator, runtimeGate)
	if err != nil {
		newCleanup(nil).Cleanup()
		return nil, err
	}

	lifecycle := newCleanup(radarRunner)
	if err := radarAdminController.BindRunner(radarRunner); err != nil {
		lifecycle.Cleanup()
		return nil, err
	}
	radarRunner.Start()
	return &Application{Server: httpServer, PromptAudit: promptAudit, PluginManager: pluginManager, Concurrency: concurrencyService, Lifecycle: lifecycle, Cleanup: lifecycle.Cleanup}, nil
}

func providePluginHostInfo(buildInfo handler.BuildInfo) service.PluginHostInfo {
	return service.PluginHostInfo{
		Version:   buildInfo.Version,
		BuildType: buildInfo.BuildType,
	}
}
func provideCleanup(
	entClient *ent.Client,
	rdb *redis.Client,
	opsMetricsCollector *service.OpsMetricsCollector,
	opsAggregation *service.OpsAggregationService,
	opsAlertEvaluator *service.OpsAlertEvaluatorService,
	opsCleanup *service.OpsCleanupService,
	opsScheduledReport *service.OpsScheduledReportService,
	opsSystemLogSink *service.OpsSystemLogSink,
	opsService *service.OpsService,
	opsIngressReject *service.OpsIngressRejectAggregator,
	apiKeyService *service.APIKeyService,
	authCacheInvalidationWorker *service.AuthCacheInvalidationWorker,
	notificationEmailWorker *service.NotificationEmailOutboxWorker,
	apiKeyRotation *service.APIKeyRotationService,
	usageBillingOutboxWorker *service.UsageBillingOutboxWorker,
	schedulerSnapshot *service.SchedulerSnapshotService,
	tokenRefresh *service.TokenRefreshService,
	accountExpiry *service.AccountExpiryService,
	cnProviderBalanceCheck *service.CNProviderBalanceCheckService,
	flovaCreditsSync *service.FlovaCreditsSyncService,
	codexVersionSync *service.OpenAICodexVersionSyncService,
	claudeCodeVersionSync *service.ClaudeCodeVersionSyncService,
	proxyExpiry *service.ProxyExpiryService,
	subscriptionExpiry *service.SubscriptionExpiryService,
	vipReconcile *service.VIPReconcileService,
	vipIncrementalReconcile *service.VIPIncrementalReconcileService,
	usageCleanup *service.UsageCleanupService,
	idempotencyCleanup *service.IdempotencyCleanupService,
	geminiCachedContent *service.GeminiCachedContentService,
	batchImageCleanup *service.BatchImageCleanupService,
	batchImageWorker *service.BatchImageWorkerRuntime,
	videoSpoolRuntime *service.VideoSpoolRuntime,
	videoTaskRuntime *service.VideoTaskRuntime,
	grokVideoTasks *service.GrokVideoTaskService,
	videoCallbackRuntime *service.VideoCallbackRuntime,
	videoCapabilityProbeRuntime *service.VideoCapabilityProbeRuntime,
	pricing *service.PricingService,
	emailQueue *service.EmailQueueService,
	billingCache *service.BillingCacheService,
	usageRecordWorkerPool *service.UsageRecordWorkerPool,
	usageBillingLanes *service.UsageBillingLaneCombiner,
	balanceNotify *service.BalanceNotifyService,
	digestSessions *service.DigestSessionStore,
	subscriptionService *service.SubscriptionService,
	oauth *service.OAuthService,
	openaiOAuth *service.OpenAIOAuthService,
	geminiOAuth *service.GeminiOAuthService,
	antigravityOAuth *service.AntigravityOAuthService,
	grokOAuth *service.GrokOAuthService,
	compatibleGateway *service.OpenAIGatewayService,
	scheduledTestRunner *service.ScheduledTestRunnerService,
	backupSvc *service.BackupService,
	paymentOrderExpiry *service.PaymentOrderExpiryService,
	billingRecovery *service.BillingRecoveryService,
	miniMaxRemainsSyncRunner *service.MiniMaxRemainsSyncRunner,
	deepSeekBalanceHealthRunner *service.DeepSeekBalanceHealthRunner,
	channelMonitorRunner *service.ChannelMonitorRunner,
	channelMonitorV2Aggregator *service.ChannelMonitorV2Aggregator,
	modelCatalogRefreshRunner *service.ModelCatalogRefreshRunner,
	quotaFlusher *service.UserPlatformQuotaUsageFlusher,
	upstreamBillingProbe *service.UpstreamBillingProbeService,
	ollamaCloudUsage *service.OllamaCloudUsageService,
	opencodeGoUsage *service.OpenCodeGoUsageService,
	auditLog *service.AuditLogService,
	openAIAutoReset *service.OpenAIQuotaAutoResetService,
	promptAudit *securityaudit.PromptService,
	pluginManager *service.PluginManager,
) cleanupFactory {
	return func(radarRunner *service.RadarRunner) *AppLifecycle {
		return provideAppLifecycle(
			entClient,
			rdb,
			opsMetricsCollector,
			opsAggregation,
			opsAlertEvaluator,
			opsCleanup,
			opsScheduledReport,
			opsSystemLogSink,
			opsService,
			opsIngressReject,
			apiKeyService,
			authCacheInvalidationWorker,
			notificationEmailWorker,
			apiKeyRotation,
			usageBillingOutboxWorker,
			schedulerSnapshot,
			tokenRefresh,
			accountExpiry,
			cnProviderBalanceCheck,
			flovaCreditsSync,
			codexVersionSync,
			claudeCodeVersionSync,
			proxyExpiry,
			subscriptionExpiry,
			vipReconcile,
			vipIncrementalReconcile,
			usageCleanup,
			idempotencyCleanup,
			geminiCachedContent,
			batchImageCleanup,
			batchImageWorker,
			videoSpoolRuntime,
			videoTaskRuntime,
			grokVideoTasks,
			videoCallbackRuntime,
			videoCapabilityProbeRuntime,
			pricing,
			emailQueue,
			billingCache,
			usageRecordWorkerPool,
			usageBillingLanes,
			balanceNotify,
			digestSessions,
			subscriptionService,
			oauth,
			openaiOAuth,
			geminiOAuth,
			antigravityOAuth,
			grokOAuth,
			compatibleGateway,
			scheduledTestRunner,
			backupSvc,
			paymentOrderExpiry,
			billingRecovery,
			miniMaxRemainsSyncRunner,
			deepSeekBalanceHealthRunner,
			channelMonitorRunner,
			channelMonitorV2Aggregator,
			modelCatalogRefreshRunner,
			quotaFlusher,
			upstreamBillingProbe,
			ollamaCloudUsage,
			opencodeGoUsage,
			auditLog,
			openAIAutoReset,
			promptAudit,
			pluginManager,
			radarRunner,
		)
	}
}

func provideAppLifecycle(
	entClient *ent.Client,
	rdb *redis.Client,
	opsMetricsCollector *service.OpsMetricsCollector,
	opsAggregation *service.OpsAggregationService,
	opsAlertEvaluator *service.OpsAlertEvaluatorService,
	opsCleanup *service.OpsCleanupService,
	opsScheduledReport *service.OpsScheduledReportService,
	opsSystemLogSink *service.OpsSystemLogSink,
	opsService *service.OpsService,
	opsIngressReject *service.OpsIngressRejectAggregator,
	apiKeyService *service.APIKeyService,
	authCacheInvalidationWorker *service.AuthCacheInvalidationWorker,
	notificationEmailWorker *service.NotificationEmailOutboxWorker,
	apiKeyRotation *service.APIKeyRotationService,
	usageBillingOutboxWorker *service.UsageBillingOutboxWorker,
	schedulerSnapshot *service.SchedulerSnapshotService,
	tokenRefresh *service.TokenRefreshService,
	accountExpiry *service.AccountExpiryService,
	cnProviderBalanceCheck *service.CNProviderBalanceCheckService,
	flovaCreditsSync *service.FlovaCreditsSyncService,
	codexVersionSync *service.OpenAICodexVersionSyncService,
	claudeCodeVersionSync *service.ClaudeCodeVersionSyncService,
	proxyExpiry *service.ProxyExpiryService,
	subscriptionExpiry *service.SubscriptionExpiryService,
	vipReconcile *service.VIPReconcileService,
	vipIncrementalReconcile *service.VIPIncrementalReconcileService,
	usageCleanup *service.UsageCleanupService,
	idempotencyCleanup *service.IdempotencyCleanupService,
	geminiCachedContent *service.GeminiCachedContentService,
	batchImageCleanup *service.BatchImageCleanupService,
	batchImageWorker *service.BatchImageWorkerRuntime,
	videoSpoolRuntime *service.VideoSpoolRuntime,
	videoTaskRuntime *service.VideoTaskRuntime,
	grokVideoTasks *service.GrokVideoTaskService,
	videoCallbackRuntime *service.VideoCallbackRuntime,
	videoCapabilityProbeRuntime *service.VideoCapabilityProbeRuntime,
	pricing *service.PricingService,
	emailQueue *service.EmailQueueService,
	billingCache *service.BillingCacheService,
	usageRecordWorkerPool *service.UsageRecordWorkerPool,
	usageBillingLanes *service.UsageBillingLaneCombiner,
	balanceNotify *service.BalanceNotifyService,
	digestSessions *service.DigestSessionStore,
	subscriptionService *service.SubscriptionService,
	oauth *service.OAuthService,
	openaiOAuth *service.OpenAIOAuthService,
	geminiOAuth *service.GeminiOAuthService,
	antigravityOAuth *service.AntigravityOAuthService,
	grokOAuth *service.GrokOAuthService,
	compatibleGateway *service.OpenAIGatewayService,
	scheduledTestRunner *service.ScheduledTestRunnerService,
	backupSvc *service.BackupService,
	paymentOrderExpiry *service.PaymentOrderExpiryService,
	billingRecovery *service.BillingRecoveryService,
	miniMaxRemainsSyncRunner *service.MiniMaxRemainsSyncRunner,
	deepSeekBalanceHealthRunner *service.DeepSeekBalanceHealthRunner,
	channelMonitorRunner *service.ChannelMonitorRunner,
	channelMonitorV2Aggregator *service.ChannelMonitorV2Aggregator,
	modelCatalogRefreshRunner *service.ModelCatalogRefreshRunner,
	quotaFlusher *service.UserPlatformQuotaUsageFlusher,
	upstreamBillingProbe *service.UpstreamBillingProbeService,
	ollamaCloudUsage *service.OllamaCloudUsageService,
	opencodeGoUsage *service.OpenCodeGoUsageService,
	auditLog *service.AuditLogService,
	openAIAutoReset *service.OpenAIQuotaAutoResetService,
	promptAudit *securityaudit.PromptService,
	pluginManager *service.PluginManager,
	radarRunner *service.RadarRunner,
) *AppLifecycle {
	type cleanupStep struct {
		name string
		fn   func() error
	}

	runParallel := func(steps []cleanupStep) {
		var wg sync.WaitGroup
		for i := range steps {
			step := steps[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := step.fn(); err != nil {
					log.Printf("[Cleanup] %s failed: %v", step.name, err)
					return
				}
				log.Printf("[Cleanup] %s succeeded", step.name)
			}()
		}
		wg.Wait()
	}

	// Background schedulers & queue consumers that should stop as soon as a
	// retiring worker begins draining (guarded by bgStopOnce so they never run twice).
	backgroundSteps := []cleanupStep{
		{"OpenAIQuotaAutoResetService", func() error {
			if openAIAutoReset != nil {
				openAIAutoReset.Stop()
			}
			return nil
		}},
		{"OpsScheduledReportService", func() error {
			if opsScheduledReport != nil {
				opsScheduledReport.Stop()
			}
			return nil
		}},
		{"OpsCleanupService", func() error {
			if opsCleanup != nil {
				opsCleanup.Stop()
			}
			return nil
		}},
		{"OpsAlertEvaluatorService", func() error {
			if opsAlertEvaluator != nil {
				opsAlertEvaluator.Stop()
			}
			return nil
		}},
		{"OpsAggregationService", func() error {
			if opsAggregation != nil {
				opsAggregation.Stop()
			}
			return nil
		}},
		{"UsageCleanupService", func() error {
			if usageCleanup != nil {
				usageCleanup.Stop()
			}
			return nil
		}},
		{"IdempotencyCleanupService", func() error {
			if idempotencyCleanup != nil {
				idempotencyCleanup.Stop()
			}
			return nil
		}},
		{"BatchImageCleanupService", func() error {
			if batchImageCleanup != nil {
				batchImageCleanup.Stop()
			}
			return nil
		}},
		{"BatchImageWorkerRuntime", func() error {
			if batchImageWorker != nil {
				batchImageWorker.Stop()
			}
			return nil
		}},
		{"AccountExpiryService", func() error {
			if accountExpiry != nil {
				accountExpiry.Stop()
			}
			return nil
		}},
		{"CNProviderBalanceCheckService", func() error {
			if cnProviderBalanceCheck != nil {
				cnProviderBalanceCheck.Stop()
			}
			return nil
		}},
		{"OpenAICodexVersionSyncService", func() error {
			if codexVersionSync != nil {
				codexVersionSync.Stop()
			}
			return nil
		}},
		{"ClaudeCodeVersionSyncService", func() error {
			if claudeCodeVersionSync != nil {
				claudeCodeVersionSync.Stop()
			}
			return nil
		}},
		{"ProxyExpiryService", func() error {
			if proxyExpiry != nil {
				proxyExpiry.Stop()
			}
			return nil
		}},
		{"SubscriptionExpiryService", func() error {
			if subscriptionExpiry != nil {
				subscriptionExpiry.Stop()
			}
			return nil
		}},
		{"ScheduledTestRunnerService", func() error {
			if scheduledTestRunner != nil {
				scheduledTestRunner.Stop()
			}
			return nil
		}},
		{"BackupService", func() error {
			if backupSvc != nil {
				backupSvc.Stop()
			}
			return nil
		}},
		{"PaymentOrderExpiryService", func() error {
			if paymentOrderExpiry != nil {
				paymentOrderExpiry.Stop()
			}
			return nil
		}},
		{"ChannelMonitorV2Aggregator", func() error {
			if channelMonitorV2Aggregator != nil {
				channelMonitorV2Aggregator.Stop()
			}
			return nil
		}},
		{"ChannelMonitorRunner", func() error {
			if channelMonitorRunner != nil {
				channelMonitorRunner.Stop()
			}
			return nil
		}},
		{"UpstreamBillingProbeService", func() error {
			if upstreamBillingProbe != nil {
				upstreamBillingProbe.Stop()
			}
			return nil
		}},
		{"OllamaCloudUsageService", func() error {
			if ollamaCloudUsage != nil {
				ollamaCloudUsage.Stop()
			}
			return nil
		}},
		{"OpenCodeGoUsageService", func() error {
			if opencodeGoUsage != nil {
				opencodeGoUsage.Stop()
			}
			return nil
		}},
		// Fork-owned schedulers and lease/outbox-based queue consumers. Their work is durable
		// in PostgreSQL, so a replacement worker (or the next start) resumes it.
		{"APIKeyEmailAutomation", func() error {
			if apiKeyRotation != nil {
				apiKeyRotation.Stop()
			}
			if notificationEmailWorker != nil {
				notificationEmailWorker.Stop()
			}
			return nil
		}},
		{"FlovaCreditsSyncService", func() error {
			if flovaCreditsSync != nil {
				flovaCreditsSync.Stop()
			}
			return nil
		}},
		{"VIPReconcileService", func() error {
			if vipReconcile != nil {
				vipReconcile.Stop()
			}
			return nil
		}},
		{"VIPIncrementalReconcileService", func() error {
			if vipIncrementalReconcile != nil {
				vipIncrementalReconcile.Stop()
			}
			return nil
		}},
		{"VideoSpoolRuntime", func() error {
			if videoSpoolRuntime != nil {
				videoSpoolRuntime.Stop()
			}
			return nil
		}},
		{"GrokVideoTasks", func() error {
			if grokVideoTasks != nil {
				grokVideoTasks.Stop()
			}
			return nil
		}},
		{"VideoTaskRuntime", func() error {
			if videoTaskRuntime != nil {
				videoTaskRuntime.Stop()
			}
			return nil
		}},
		{"VideoCallbackRuntime", func() error {
			if videoCallbackRuntime != nil {
				videoCallbackRuntime.Stop()
			}
			return nil
		}},
		{"VideoCapabilityProbeRuntime", func() error {
			if videoCapabilityProbeRuntime != nil {
				videoCapabilityProbeRuntime.Stop()
			}
			return nil
		}},
		{"RadarRunner", func() error {
			if radarRunner == nil {
				return nil
			}
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return radarRunner.Stop(stopCtx)
		}},
	}

	var bgStopOnce sync.Once
	stopBackground := func() {
		bgStopOnce.Do(func() {
			runParallel(backgroundSteps)
		})
	}

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// Request-serving support services are kept alive during drain and stopped here
			// in parallel with stopBackground (which is idempotent via bgStopOnce and joins
			// any drain-triggered background stop), so a slow background job never delays
			// flushing billing/usage/audit buffers before closing Redis and Ent.
			requestSupportSteps := []cleanupStep{
				{"DigestSessionStore", func() error {
					if digestSessions != nil {
						digestSessions.Close()
					}
					return nil
				}},
				{"BalanceNotifyService", func() error {
					if balanceNotify != nil {
						balanceNotify.Stop()
					}
					return nil
				}},
				{"PluginManager", func() error {
					if pluginManager != nil {
						pluginManager.Stop()
					}
					return nil
				}},
				{"OpsIngressRejectAggregator", func() error {
					if opsIngressReject != nil {
						opsIngressReject.Stop()
					}
					return nil
				}},
				{"AuthCacheInvalidationWorker", func() error {
					if authCacheInvalidationWorker != nil {
						authCacheInvalidationWorker.Stop()
					}
					return nil
				}},
				{"AuthCacheInvalidationSubscriber", func() error {
					if apiKeyService != nil {
						apiKeyService.StopAuthCacheInvalidationSubscriber()
					}
					return nil
				}},
				{"OpsRuntimeSettingsRefresh", func() error {
					if opsService != nil {
						opsService.StopRuntimeSettingsRefresh()
					}
					return nil
				}},
				{"PromptAuditService", func() error {
					if promptAudit != nil {
						return promptAudit.Shutdown(ctx)
					}
					return nil
				}},
				{"OpsSystemLogSink", func() error {
					if opsSystemLogSink != nil {
						opsSystemLogSink.Stop()
					}
					return nil
				}},
				{"AuditLogService", func() error {
					if auditLog != nil {
						auditLog.Stop()
					}
					return nil
				}},
				{"OpsMetricsCollector", func() error {
					if opsMetricsCollector != nil {
						opsMetricsCollector.Stop()
					}
					return nil
				}},
				{"SchedulerSnapshotService", func() error {
					if schedulerSnapshot != nil {
						schedulerSnapshot.Stop()
					}
					return nil
				}},
				{"GeminiCachedContentService", func() error {
					if geminiCachedContent != nil {
						geminiCachedContent.Stop()
					}
					return nil
				}},
				{"TokenRefreshService", func() error {
					if tokenRefresh != nil {
						tokenRefresh.Stop()
					}
					return nil
				}},
				{"SubscriptionService", func() error {
					if subscriptionService != nil {
						subscriptionService.Stop()
					}
					return nil
				}},
				{"PricingService", func() error {
					if pricing != nil {
						pricing.Stop()
					}
					return nil
				}},
				{"EmailQueueService", func() error {
					if emailQueue != nil {
						emailQueue.Stop()
					}
					return nil
				}},
				{"BillingCacheService", func() error {
					if billingCache != nil {
						billingCache.Stop()
					}
					return nil
				}},
				{"UsageRecordWorkerPool", func() error {
					if usageRecordWorkerPool != nil {
						usageRecordWorkerPool.Stop()
					}
					return nil
				}},
				{"UsageBillingLaneCombiner", func() error {
					if usageBillingLanes != nil {
						usageBillingLanes.Stop()
					}
					return nil
				}},
				{"OAuthService", func() error {
					if oauth != nil {
						oauth.Stop()
					}
					return nil
				}},
				{"OpenAIOAuthService", func() error {
					if openaiOAuth != nil {
						openaiOAuth.Stop()
					}
					return nil
				}},
				{"GeminiOAuthService", func() error {
					if geminiOAuth != nil {
						geminiOAuth.Stop()
					}
					return nil
				}},
				{"AntigravityOAuthService", func() error {
					if antigravityOAuth != nil {
						antigravityOAuth.Stop()
					}
					return nil
				}},
				{"GrokOAuthService", func() error {
					if grokOAuth != nil {
						grokOAuth.Stop()
					}
					return nil
				}},
				{"OpenAIWSPool", func() error {
					if compatibleGateway != nil {
						compatibleGateway.CloseOpenAIWSPool()
					}
					return nil
				}},
				{"UserPlatformQuotaUsageFlusher", func() error {
					if quotaFlusher != nil {
						quotaFlusher.Stop()
					}
					return nil
				}},
				// The billing outbox keeps settling usage written by draining requests.
				{"UsageBillingOutboxWorker", func() error {
					if usageBillingOutboxWorker != nil {
						usageBillingOutboxWorker.Stop()
					}
					return nil
				}},
				{"ModelCatalogRefreshRunner", func() error {
					if modelCatalogRefreshRunner != nil {
						modelCatalogRefreshRunner.Stop()
					}
					return nil
				}},
			}

			infraSteps := []cleanupStep{
				{"Redis", func() error {
					if rdb == nil {
						return nil
					}
					return rdb.Close()
				}},
				{"Ent", func() error {
					if entClient == nil {
						return nil
					}
					return entClient.Close()
				}},
			}

			runSequential := func(steps []cleanupStep) {
				for i := range steps {
					step := steps[i]
					if err := step.fn(); err != nil {
						log.Printf("[Cleanup] %s failed: %v", step.name, err)
						continue
					}
					log.Printf("[Cleanup] %s succeeded", step.name)
				}
			}

			var appWG sync.WaitGroup
			appWG.Add(2)
			go func() {
				defer appWG.Done()
				stopBackground()
			}()
			go func() {
				defer appWG.Done()
				runParallel(requestSupportSteps)
			}()
			appWG.Wait()
			runSequential(infraSteps)

			select {
			case <-ctx.Done():
				log.Printf("[Cleanup] Warning: cleanup timed out after 10 seconds")
			default:
				log.Printf("[Cleanup] All cleanup steps completed")
			}
		})
	}

	return &AppLifecycle{
		StopBackground: stopBackground,
		Cleanup:        cleanup,
	}
}
