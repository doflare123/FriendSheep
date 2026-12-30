package server

import (
	"friendship/handlers"
	"friendship/middlewares"
	"friendship/routes"
	"friendship/services"
	events "friendship/services/events"
	group "friendship/services/groups"
	"friendship/services/notifications"
	"friendship/services/references"
	"friendship/services/register"
	"friendship/services/statistics"
	"friendship/services/sub"
	"friendship/services/users"
	"friendship/utils"
)

func (s *Server) initRouters() {
	verificationKeys := map[string]string{}
	if s.cfg.JWTPreviousKeyID != "" && s.cfg.JWTPreviousSecretKey != "" {
		verificationKeys[s.cfg.JWTPreviousKeyID] = s.cfg.JWTPreviousSecretKey
	}
	jwtService := utils.NewJWTUtilsWithConfig(s.cfg.JWTSecretKey, utils.JWTConfig{
		Issuer:           s.cfg.Auth.Issuer,
		Audience:         s.cfg.Auth.Audience,
		KeyID:            s.cfg.JWTKeyID,
		VerificationKeys: verificationKeys,
		AccessTTL:        s.cfg.Auth.AccessTokenTTL,
		ClockSkew:        s.cfg.Auth.ClockSkew,
	})
	authSessionStore, err := services.NewRedisAuthSessionStore(s.redis, services.AuthSessionStoreConfig{
		RefreshTTL: s.cfg.Auth.RefreshTokenTTL,
	})
	if err != nil {
		s.logger.Fatal("Failed to create auth session store", "error", err)
	}
	jwtMiddleware := middlewares.NewAuthMiddleware(jwtService, authSessionStore)
	jwtMiddleware.SetRateLimiter(s.rateLimiter)
	inboxClient, err := notifications.NewHTTPNotificationInboxClient(
		s.cfg.NotifyServiceBaseURL,
		s.cfg.NotifyServiceToken,
		s.cfg.NotifyServiceHTTPTimeout,
	)
	if err != nil {
		s.logger.Fatal("Failed to create notification inbox client", "error", err)
	}
	notificationH := handlers.NewNotificationsHandler(inboxClient)
	routes.RegisterNotificationRoutes(s.engine, notificationH, jwtMiddleware.RequireAuth())
	var pushRegistry notifications.PushDeviceRegistry
	if s.cfg.NotifyPushProviderProject != "" {
		pushRegistry, err = notifications.NewHTTPPushDeviceRegistryClient(
			s.cfg.NotifyServiceBaseURL, s.cfg.NotifyServiceToken, s.cfg.NotifyServiceHTTPTimeout,
			s.cfg.NotifyPushProviderProject, s.cfg.NotifyPushEnvironment,
		)
		if err != nil {
			s.logger.Fatal("Не удалось настроить клиент реестра push-устройств", "ошибка", err)
		}
	}
	routes.RegisterPushDeviceRoutes(s.engine, handlers.NewPushDevicesHandler(pushRegistry), jwtMiddleware.RequireAuth())
	routes.RegisterInternalPushSessionRoutes(s.engine, handlers.NewPushSessionHandler(authSessionStore), middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken))
	uniqueConfig := statistics.DefaultUniquePeopleConfig()
	uniqueConfig.ClaimBatch = s.cfg.UniquePeople.ClaimBatch
	uniqueConfig.Concurrency = s.cfg.UniquePeople.Concurrency
	uniqueConfig.QueryTimeout = s.cfg.UniquePeople.QueryTimeout
	uniqueConfig.LeaseDuration = s.cfg.UniquePeople.LeaseDuration
	uniqueConfig.RetryBase = s.cfg.UniquePeople.RetryBase
	uniqueConfig.RetryMax = s.cfg.UniquePeople.RetryMax
	statisticsService := statistics.NewService(statistics.NewGORMStoreWithUniquePeopleConfig(s.postgres, uniqueConfig))
	profileService := users.NewProfileService(users.NewGORMProfileStore(s.postgres), statisticsService)
	searchService := users.NewSearchService(users.NewGORMSearchStore(s.postgres))
	routes.RegisterUserSearchRoutes(s.engine, handlers.NewUserSearchHandler(searchService), jwtMiddleware.RequireAuth())
	routes.RegisterUserProfileRoutes(s.engine, handlers.NewUserProfileHandler(profileService), jwtMiddleware.RequireAuth())
	editService := users.NewEditService(users.NewGORMEditStore(s.postgres), s.profileImages)
	routes.RegisterUserEditRoutes(s.engine, handlers.NewUserEditHandler(editService), jwtMiddleware.RequireAuth())
	statisticsTriggers := events.NewStatisticsTriggerService(events.NewGORMStatisticsTriggerReader(s.postgres), events.NewGORMStatisticsTriggerBackfiller(s.postgres))
	statisticsH := handlers.NewStatisticsHandler(statisticsService, statisticsTriggers)
	routes.RegisterStatisticsRoutes(s.engine, statisticsH, jwtMiddleware.RequireAuth())
	routes.RegisterInternalStatisticsRoutes(s.engine, statisticsH, middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken))
	uniqueService := statistics.NewUniquePeopleService(statistics.NewGORMUniquePeopleStore(s.postgres), uniqueConfig, nil)
	routes.RegisterInternalUniquePeopleRoutes(s.engine, handlers.NewUniquePeopleHandler(uniqueService), middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken))

	groupRoleMiddleware := middlewares.NewGroupRoleMiddleware(s.postgres)

	//регистрация и авторизация
	authsrv := services.NewAuthService(s.logger, jwtService, s.postgres, authSessionStore)
	authH := handlers.NewAuthHandler(authsrv)
	routes.RegisterAuthRoutes(s.engine, authH, jwtMiddleware)
	registrationStore := register.NewGORMRegistrationStore(s.postgres)
	regsrv, err := register.NewRegisterSrv(s.logger, s.sessionStore, registrationStore, &s.cfg, authsrv)
	if err != nil {
		s.logger.Fatal("Failed to create register service", "error", err)
	}
	regH := handlers.NewRegisterHandler(regsrv)
	routes.RegisterRegRoutes(s.engine, regH)

	//саб функции
	imgsrv := sub.NewImgService(s.logger, s.S3, s.validators.Image)
	subH := handlers.NewSubHandler(imgsrv)
	routes.RegisterSubRoutes(s.engine, subH, jwtMiddleware)

	//регистрация групп
	groupsrv := group.NewGroupService(s.logger, group.NewGORMGroupRepository(s.postgres))
	groupH := handlers.NewGroupHandler(groupsrv)
	routes.RegisterGroupsRoutes(s.engine, groupH, jwtMiddleware, groupRoleMiddleware)
	routes.RegisterUserGroupsRoutes(s.engine, groupH, jwtMiddleware)

	//регистрация событий
	eventUnitOfWork := events.NewGORMEventUnitOfWork(s.postgres)
	eventMembershipService := events.NewEventMembershipService(s.logger, eventUnitOfWork)
	eventCommandService := events.NewEventCommandService(s.logger, eventUnitOfWork)
	eventReadStore := events.NewGORMEventReadStore(s.postgres)
	eventReadService := events.NewEventReadService(s.logger, eventReadStore)
	eventAdminReader := events.NewGORMEventAdminReader(s.postgres)
	eventAdminService := events.NewEventAdminService(s.logger, eventAdminReader, eventUnitOfWork)
	eventLifecycleStore := events.NewGORMEventLifecycleStore(s.postgres)
	eventLifecycleService := events.NewEventLifecycleService(eventLifecycleStore, nil)
	eventLifecycleH := handlers.NewEventLifecycleHandler(eventLifecycleService)
	eventLifecycleScheduleReader := events.NewGORMEventLifecycleScheduleOutboxReader(s.postgres)
	eventLifecycleScheduleService := events.NewEventLifecycleScheduleOutboxService(eventLifecycleScheduleReader)
	eventLifecycleScheduleH := handlers.NewEventLifecycleScheduleOutboxHandler(eventLifecycleScheduleService)
	eventReminderIntentReader := events.NewGORMEventReminderIntentOutboxReader(s.postgres)
	eventReminderIntentService := events.NewEventReminderIntentService(eventReminderIntentReader)
	eventReminderIntentH := handlers.NewEventReminderIntentOutboxHandler(eventReminderIntentService)
	popularEventsH := handlers.NewPopularEventsHandler(s.popularEventsService)
	eventsH := handlers.NewEventsHandler(handlers.EventsHandlerDependencies{
		Membership: eventMembershipService,
		Commands:   eventCommandService,
		Reads:      eventReadService,
		Admin:      eventAdminService,
	})
	routes.RegisterEventsRoutes(s.engine, eventsH, popularEventsH, jwtMiddleware, groupRoleMiddleware)
	routes.RegisterInternalEventLifecycleRoutes(
		s.engine,
		eventLifecycleH,
		middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken),
	)
	routes.RegisterInternalEventLifecycleScheduleRoutes(
		s.engine,
		eventLifecycleScheduleH,
		middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken),
	)
	routes.RegisterInternalEventReminderIntentRoutes(
		s.engine,
		eventReminderIntentH,
		middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken),
	)
	reminderRecipientStore := notifications.NewGORMEventReminderRecipientStore(s.postgres)
	reminderPreferenceReader := notifications.NewEventReminderPreferenceReader(s.cfg.NotifyPushRemindersEnabled)
	reminderRecipientService := notifications.NewEventReminderRecipientService(reminderRecipientStore, reminderPreferenceReader)
	reminderRecipientH := handlers.NewEventReminderRecipientsHandler(reminderRecipientService)
	routes.RegisterInternalEventReminderRecipientRoutes(
		s.engine,
		reminderRecipientH,
		middlewares.NewInternalTokenMiddleware(s.cfg.NotifyServiceToken),
	)

	referenceStore := references.NewGORMReferenceStore(s.postgres)
	referenceService := references.NewReferenceService(referenceStore)
	referencesH := handlers.NewReferencesHandler(referenceService)
	routes.RegisterReferencesRoutes(s.engine, referencesH)
}
