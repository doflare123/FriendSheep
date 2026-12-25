package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"notify_service/internal/application"
	"notify_service/internal/bootstrap"
	"notify_service/internal/config"
	"notify_service/internal/database"
	"notify_service/internal/fcm"
	"notify_service/internal/httpserver"
	"notify_service/internal/lifecycle"
	"notify_service/internal/logging"
	"notify_service/internal/pushdevices"
	"notify_service/internal/reminders"
	"notify_service/internal/statistics"
	"notify_service/internal/uniquepeople"
)

func main() {
	if err := run(); err != nil {
		logging.New(os.Stderr, slog.LevelInfo).Error("notify_service остановлен с ошибкой", "ошибка", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return err
	}
	logger := logging.New(os.Stdout, cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var sender reminders.PushSender
	if cfg.FCMEnabled {
		sender, err = fcm.New(ctx, cfg.PushRegistry.AllowedScopes)
		if err != nil {
			return err
		}
	}

	return bootstrap.Run(ctx, cfg, logger, bootstrap.Dependencies{
		OpenDatabase: func(ctx context.Context, cfg config.Config) (bootstrap.Database, error) {
			return database.Open(ctx, cfg.DatabaseURL, cfg.DatabaseConnectTimeout)
		},
		Migrate: func(ctx context.Context, connection bootstrap.Database) error {
			db, ok := connection.(*sql.DB)
			if !ok {
				return errors.New("неподдерживаемое соединение с базой данных уведомлений")
			}
			return database.Migrate(ctx, db)
		},
		BuildApplication: func() (*application.Application, error) {
			// Реестр каналов reminder-среза собирается внутри reminders.Manager;
			// общий контейнер application пока не владеет отдельными каналами.
			return application.New(), nil
		},
		ServeHTTP: func(
			ctx context.Context,
			cfg config.Config,
			logger *slog.Logger,
			connection bootstrap.Database,
			_ *application.Application,
		) (serveErr error) {
			db, ok := connection.(*sql.DB)
			if !ok {
				return errors.New("неподдерживаемое соединение с базой данных notify_service")
			}
			var registry httpserver.PushDevices
			var pushDeviceManager *pushdevices.Manager
			var pushDispatch reminders.PushDispatchDependencies
			if cfg.PushRegistry != nil {
				devices, err := pushdevices.NewRegistry(db, *cfg.PushRegistry)
				if err != nil {
					return err
				}
				registry = devices
				sessionChecker, err := pushdevices.NewHTTPMonolithSessionChecker(
					cfg.MonolithBaseURL,
					cfg.InternalToken,
					cfg.MonolithHTTPTimeout,
					nil,
				)
				if err != nil {
					return err
				}
				pushDeviceManager, err = pushdevices.NewManager(
					logger,
					devices,
					sessionChecker,
					pushdevices.DefaultReconciliationInterval,
					pushdevices.MaxReconciliationPageSize,
				)
				if err != nil {
					return err
				}
				if err := pushDeviceManager.Start(ctx); err != nil {
					return err
				}
				pushDispatch = reminders.PushDispatchDependencies{
					Authorize: func(ctx context.Context, installationID, bindingID string, userID uint64) (reminders.PushAddress, bool, error) {
						address, allowed, err := pushDeviceManager.Authorize(ctx, installationID, bindingID, userID)
						return reminders.PushAddress{
							Version: address.Version, Platform: address.Platform, Provider: address.Provider,
							ProviderProject: address.ProviderProject, Environment: address.Environment, ProviderToken: address.ProviderToken,
						}, allowed, err
					},
					Invalidate: devices.InvalidateAddressTx,
				}
				defer func() {
					if err := pushDeviceManager.Stop(cfg.HTTPShutdownTimeout); err != nil {
						logger.Warn("push device manager завершился по таймауту", "ошибка", err)
						serveErr = errors.Join(serveErr, err)
					}
				}()
			}
			reminderManager, err := reminders.NewManagerWithPush(cfg, logger, db, nil, sender, pushDispatch)
			if err != nil {
				return err
			}
			lifecycleManager := lifecycle.NewManager(cfg, logger, db, nil)
			if err := lifecycleManager.Start(ctx); err != nil {
				return err
			}
			if err := reminderManager.Start(ctx); err != nil {
				_ = lifecycleManager.Stop(cfg.HTTPShutdownTimeout)
				return err
			}
			statisticsManager := statistics.NewManager(cfg, logger, db, nil)
			if err := statisticsManager.Start(ctx); err != nil {
				_ = reminderManager.Stop(cfg.HTTPShutdownTimeout)
				_ = lifecycleManager.Stop(cfg.HTTPShutdownTimeout)
				return err
			}
			uniquePeopleManager := uniquepeople.NewManager(cfg, logger, nil)
			if err := uniquePeopleManager.Start(ctx); err != nil {
				_ = statisticsManager.Stop(cfg.HTTPShutdownTimeout)
				_ = reminderManager.Stop(cfg.HTTPShutdownTimeout)
				_ = lifecycleManager.Stop(cfg.HTTPShutdownTimeout)
				return err
			}
			defer func() {
				if err := uniquePeopleManager.Stop(cfg.HTTPShutdownTimeout); err != nil {
					logger.Warn("unique people manager завершился по таймауту", "ошибка", err)
					serveErr = errors.Join(serveErr, err)
				}
				if err := statisticsManager.Stop(cfg.HTTPShutdownTimeout); err != nil {
					logger.Warn("statistics manager завершился по таймауту", "ошибка", err)
					serveErr = errors.Join(serveErr, err)
				}
				if err := reminderManager.Stop(cfg.HTTPShutdownTimeout); err != nil {
					logger.Warn("reminder manager завершился по таймауту", "ошибка", err)
					serveErr = errors.Join(serveErr, err)
				}
				if err := lifecycleManager.Stop(cfg.HTTPShutdownTimeout); err != nil {
					logger.Warn("lifecycle manager завершился по таймауту", "ошибка", err)
					serveErr = errors.Join(serveErr, err)
				}
			}()

			server := httpserver.New(cfg, logger, reminderManager, reminderManager, registry)
			logger.Info("HTTP-сервер запускается", "адрес", cfg.Address())
			return server.ListenAndServe(ctx)
		},
	})
}
