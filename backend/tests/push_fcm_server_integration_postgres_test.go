package tests

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"friendship/handlers"
	"friendship/middlewares"
	groupmodels "friendship/models/groups"
	"friendship/routes"
	"friendship/services"
	servicesevents "friendship/services/events"
	"friendship/services/notifications"
	"friendship/utils"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// TestPushFCMServerIntegrationPostgres проверяет путь от публичной регистрации
// устройств до FCM HTTP v1. Параметр PUSH_TEST_FCM_URL запускает тестовый
// runtime notify_service, поэтому интеграционный тест не требует Google ключей.
func TestPushFCMServerIntegrationPostgres(t *testing.T) {
	backendDSN := strings.TrimSpace(os.Getenv("FRIENDSHEEP_TEST_POSTGRES_DSN"))
	notifyDSN := strings.TrimSpace(os.Getenv("NOTIFY_SERVICE_TEST_POSTGRES_DSN"))
	redisURL := strings.TrimSpace(os.Getenv("FRIENDSHEEP_TEST_REDIS_URL"))
	if backendDSN == "" || notifyDSN == "" || redisURL == "" {
		t.Skip("для FCM server integration нужны две временные PostgreSQL и Redis")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	redisOptions, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal("некорректный тестовый Redis URL")
	}
	redisClient := redis.NewClient(redisOptions)
	t.Cleanup(func() { _ = redisClient.Close() })
	if err := redisClient.Ping(ctx).Err(); err != nil {
		t.Fatal("тестовая Redis недоступна")
	}

	const (
		userID        = uint(1)
		internalToken = "push-fcm-server-integration-token"
	)
	prefix := fmt.Sprintf("push-fcm-server:%d:", time.Now().UnixNano())
	sessionStore, err := services.NewRedisAuthSessionStore(pushBlackBoxRedis{client: redisClient}, services.AuthSessionStoreConfig{
		RefreshTTL: 5 * time.Minute, SessionKeyPrefix: prefix + "session:", UserSessionsPrefix: prefix + "owner:",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessionStore.RevokeAllUserSessions(context.Background(), userID) })

	backendDB := newPostgresEventCommandDB(t, backendDSN)
	seedEventReferences(t, backendDB)
	seedEventUser(t, backendDB, userID)
	groupID := seedEventGroup(t, backendDB, userID, false)
	seedEventGroupMembershipWithRole(t, backendDB, userID, groupID, groupmodels.RoleAdmin)
	genreID := seedEventGenre(t, backendDB, "Push FCM server integration")

	jwt := utils.NewJWTUtils("push-fcm-server-integration-jwt-key-at-least-32-bytes")
	auth := services.NewAuthService(&testLogger{}, jwt, &testPostgresRepository{db: backendDB}, sessionStore)
	authMiddleware := middlewares.NewAuthMiddleware(jwt, sessionStore)
	login, err := auth.IssueTokens(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	internalRouter := gin.New()
	repo := &testPostgresRepository{db: backendDB}
	intentHandler := handlers.NewEventReminderIntentOutboxHandler(
		servicesevents.NewEventReminderIntentService(servicesevents.NewGORMEventReminderIntentOutboxReader(repo)),
	)
	recipientHandler := handlers.NewEventReminderRecipientsHandler(
		notifications.NewEventReminderRecipientService(
			notifications.NewGORMEventReminderRecipientStore(repo),
			notifications.NewEventReminderPreferenceReader(true),
		),
	)
	internalAuth := middlewares.NewInternalTokenMiddleware(internalToken)
	routes.RegisterInternalEventReminderIntentRoutes(internalRouter, intentHandler, internalAuth)
	routes.RegisterInternalEventReminderRecipientRoutes(internalRouter, recipientHandler, internalAuth)
	routes.RegisterInternalPushSessionRoutes(internalRouter, handlers.NewPushSessionHandler(sessionStore), internalAuth)
	monolith := httptest.NewServer(internalRouter)
	t.Cleanup(monolith.Close)

	fcm := newPushFCMObserver(t)
	defer fcm.server.Close()
	pushEnv := pushFCMNotifyEnv(t, fcm.server.URL)
	notifyURL, stopNotify := startNotifyServiceWithStateForBlackBox(t, notifyDSN, monolith.URL, internalToken, true, pushEnv...)
	defer func() {
		if stopNotify != nil {
			stopNotify()
		}
	}()
	waitForBlackBoxReadiness(t, notifyURL)

	publicRouter := func() *gin.Engine {
		t.Helper()
		registryClient, err := notifications.NewHTTPPushDeviceRegistryClient(notifyURL, internalToken, time.Second, "friendsheep-test", "test")
		if err != nil {
			t.Fatal(err)
		}
		inboxClient, err := notifications.NewHTTPNotificationInboxClient(notifyURL, internalToken, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		public := gin.New()
		routes.RegisterAuthRoutes(public, handlers.NewAuthHandler(auth), authMiddleware)
		routes.RegisterPushDeviceRoutes(public, handlers.NewPushDevicesHandler(registryClient), authMiddleware.RequireAuth())
		routes.RegisterNotificationRoutes(public, handlers.NewNotificationsHandler(inboxClient), authMiddleware.RequireAuth())
		return public
	}
	public := publicRouter()

	firstDevice := newPushBlackBoxInstallation(t)
	secondDevice := newPushBlackBoxInstallation(t)
	first := requirePushBlackBoxMutation(t, firstDevice.put(public, login.AccessToken, 101, nil, "android"), http.StatusOK)
	second := requirePushBlackBoxMutation(t, secondDevice.put(public, login.AccessToken, 102, nil, "ios"), http.StatusOK)
	if first.State != "active" || second.State != "active" {
		t.Fatalf("регистрация устройств вернула %q и %q", first.State, second.State)
	}
	fcm.RetryFirst("test-address-" + secondDevice.id)

	input := validCreateEventCommandInput()
	input.GroupID = groupID
	input.EventTypeID = 1
	input.LocationID = 1
	input.AgeLimitID = 1
	input.Genres = []uint{genreID}
	input.StartTime = time.Now().UTC().Add(30 * time.Minute)
	events := servicesevents.NewEventCommandService(
		&testLogger{}, servicesevents.NewGORMEventUnitOfWork(&testPostgresRepository{db: backendDB}),
	)
	createReminder := func(title string) uint {
		t.Helper()
		input.Title = title
		created, err := events.CreateEvent(ctx, userID, input)
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	eventID := createReminder("Независимые результаты")

	deadline := time.Now().Add(15 * time.Second)
	var page notifications.InboxPage
	for time.Now().Before(deadline) {
		response := pushBlackBoxRequest(public, http.MethodGet, "/api/v2/users/me/notifications?limit=10&unread=true", login.AccessToken, nil, nil)
		if response.Code == http.StatusOK && json.Unmarshal(response.Body.Bytes(), &page) == nil && len(page.Items) == 1 && fcm.Count("test-address-"+firstDevice.id) == 1 && fcm.Count("test-address-"+secondDevice.id) == 2 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if len(page.Items) != 1 {
		t.Fatalf("inbox не получил одно уведомление для event=%d: %#v", eventID, page)
	}
	if firstAttempts, secondAttempts := fcm.Count("test-address-"+firstDevice.id), fcm.Count("test-address-"+secondDevice.id); firstAttempts != 1 || secondAttempts != 2 {
		t.Fatalf("FCM attempts: first=%d second=%d, ожидались 1/2", firstAttempts, secondAttempts)
	}
	notification := page.Items[0]
	fcm.requireNotification(t, "test-address-"+firstDevice.id, notification.ID, 1)
	fcm.requireNotification(t, "test-address-"+secondDevice.id, notification.ID, 2)
	if notification.ResourceID != eventID || notification.ReadAt != nil {
		t.Fatalf("inbox notification = %#v", notification)
	}

	unreadResponse := pushBlackBoxRequest(public, http.MethodGet, "/api/v2/users/me/notifications/unread-count", login.AccessToken, nil, nil)
	var unread notifications.UnreadCount
	if unreadResponse.Code != http.StatusOK || json.Unmarshal(unreadResponse.Body.Bytes(), &unread) != nil || unread.UnreadCount != 1 {
		t.Fatalf("unread count = %d/%s", unreadResponse.Code, unreadResponse.Body.String())
	}
	firstMark := pushBlackBoxRequest(public, http.MethodPatch, "/api/v2/users/me/notifications/"+notification.ID+"/read", login.AccessToken, nil, nil)
	secondMark := pushBlackBoxRequest(public, http.MethodPatch, "/api/v2/users/me/notifications/"+notification.ID+"/read", login.AccessToken, nil, nil)
	var firstRead, secondRead notifications.MarkReadResult
	if firstMark.Code != http.StatusOK || secondMark.Code != http.StatusOK ||
		json.Unmarshal(firstMark.Body.Bytes(), &firstRead) != nil || json.Unmarshal(secondMark.Body.Bytes(), &secondRead) != nil ||
		!firstRead.ReadAt.Equal(secondRead.ReadAt) {
		t.Fatalf("mark-read не идемпотентен: %d/%d", firstMark.Code, secondMark.Code)
	}
	afterRead := pushBlackBoxRequest(public, http.MethodGet, "/api/v2/users/me/notifications/unread-count", login.AccessToken, nil, nil)
	if afterRead.Code != http.StatusOK || json.Unmarshal(afterRead.Body.Bytes(), &unread) != nil || unread.UnreadCount != 0 {
		t.Fatal("после прочтения счётчик не сбросился")
	}
	db, err := sql.Open("postgres", notifyDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	waitTargets := func(id uint, state string, count int) {
		t.Helper()
		for until := time.Now().Add(15 * time.Second); time.Now().Before(until); {
			var total, delivered, matching int
			err := db.QueryRowContext(ctx, `
				SELECT count(*), count(*) FILTER (WHERE d.channel_code='in_app' AND d.state='delivered'),
				       count(*) FILTER (WHERE d.channel_code='push' AND d.state=$2)
				FROM notify_service.notifications n
				JOIN notify_service.notification_delivery_targets d ON d.notification_id=n.id
				WHERE n.resource_id=$1 AND n.user_id=$3`, id, state, userID).Scan(&total, &delivered, &matching)
			if err != nil {
				t.Fatal(err)
			}
			if total == count+1 && delivered == 1 && matching == count {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
		t.Fatalf("событие %d: не дождались in_app и %d push в состоянии %s", id, count, state)
	}
	waitTargets(eventID, "delivered", 2)
	requirePushBlackBoxMutation(t, secondDevice.detach(public, login.AccessToken, 103, second.Version), http.StatusOK)
	oldToken := "test-address-" + firstDevice.id
	newToken := "rotated-" + firstDevice.id
	// Провайдер отвечает по старой версии после завершения нового PUT.
	blocked, release := fcm.hold(t, oldToken, true)
	rotatedEvent := createReminder("Обновление адреса")
	blocked()
	body, _ := json.Marshal(map[string]any{"schemaVersion": 1, "operationId": pushBlackBoxOperation(104), "expectedVersion": first.Version, "platform": "android", "providerToken": newToken, "notificationsEnabled": true})
	rotated := requirePushBlackBoxMutation(t, pushBlackBoxRequest(public, http.MethodPut, "/api/v2/users/me/push-devices/"+firstDevice.id, login.AccessToken, body, map[string]string{"X-Installation-Secret": firstDevice.secret}), http.StatusOK)
	release()
	waitTargets(rotatedEvent, "delivered", 1)
	if fcm.Count(newToken) != 1 {
		t.Fatal("повтор не использовал новый адрес")
	}
	requirePushBlackBoxMutation(t, firstDevice.detach(public, login.AccessToken, 105, rotated.Version), http.StatusOK)
	waitTargets(createReminder("Без установок"), "pending", 0)
	device := newPushBlackBoxInstallation(t)
	requirePushBlackBoxMutation(t, device.put(public, login.AccessToken, 106, nil, "android"), http.StatusOK)
	address := "test-address-" + device.id
	// Принятие провайдером уже состоялось. Завершаем процесс до получения ответа.
	accepted, finish := fcm.hold(t, address, false)
	lost := createReminder("Потерянный ответ")
	accepted()
	stopNotify()
	stopNotify = nil
	finish()
	waitTargets(lost, "processing", 1)
	restart := func(enabled bool) {
		t.Helper()
		env := append([]string(nil), pushEnv...)
		env = append(env, fmt.Sprintf("NOTIFY_FCM_ENABLED=%t", enabled))
		notifyURL, stopNotify = startNotifyServiceWithStateForBlackBox(t, notifyDSN, monolith.URL, internalToken, false, env...)
		waitForBlackBoxReadiness(t, notifyURL)
		public = publicRouter()
	}
	restart(true)
	waitTargets(lost, "delivered", 1)
	stopNotify()
	stopNotify = nil
	restart(false)
	pending := createReminder("Выход при остановленной отправке")
	waitTargets(pending, "pending", 1)
	response := pushBlackBoxRequest(public, http.MethodGet, "/api/v2/users/me/notifications?limit=10&unread=true", login.AccessToken, nil, nil)
	var afterRestart notifications.InboxPage
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &afterRestart) != nil {
		t.Fatal("входящие недоступны при отключённой отправке")
	}
	ids := make(map[uint]string)
	for _, item := range afterRestart.Items {
		if ids[item.ResourceID] != "" {
			t.Fatal("повторная доставка создала дубликат во входящих")
		}
		ids[item.ResourceID] = item.ID
	}
	if ids[pending] == "" || ids[lost] == "" {
		t.Fatal("отсутствует запись после перезапуска или отключения отправки")
	}
	fcm.requireNotification(t, address, ids[lost], 2)
	stopNotify()
	stopNotify = nil
	if response := pushBlackBoxRequest(public, http.MethodPost, "/api/v2/auth/logout-all", login.AccessToken, nil, nil); response.Code != http.StatusNoContent {
		t.Fatalf("logout-all: %d", response.Code)
	}
	restart(true)
	waitTargets(pending, "terminal_failed", 1)
	if fcm.Count(address) != 2 {
		t.Fatal("отозванная сессия получила push после перезапуска")
	}
}

type pushFCMObserver struct {
	heldToken  string
	onHeld     func(http.ResponseWriter, *http.Request)
	server     *httptest.Server
	mu         sync.Mutex
	attempts   map[string][]string
	retryFirst map[string]bool
}

func newPushFCMObserver(t *testing.T) *pushFCMObserver {
	t.Helper()
	observer := &pushFCMObserver{attempts: make(map[string][]string), retryFirst: make(map[string]bool)}
	observer.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/projects/friendsheep-test/messages:send" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		var payload struct {
			Message struct {
				Token string            `json:"token"`
				Data  map[string]string `json:"data"`
			}
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || payload.Message.Token == "" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		observer.mu.Lock()
		observer.attempts[payload.Message.Token] = append(observer.attempts[payload.Message.Token], payload.Message.Data["notificationId"])
		attempt := len(observer.attempts[payload.Message.Token])
		retry := observer.retryFirst[payload.Message.Token] && attempt == 1
		if observer.heldToken == payload.Message.Token {
			respond := observer.onHeld
			observer.heldToken = ""
			observer.mu.Unlock()
			respond(writer, request)
			return
		}
		observer.mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		if retry {
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte("{\"error\":{\"status\":\"UNAVAILABLE\"}}"))
			return
		}
		_, _ = fmt.Fprintf(writer, "{\"name\":\"projects/friendsheep-test/messages/%d\"}", attempt)
	}))
	return observer
}

func (o *pushFCMObserver) hold(t *testing.T, token string, reject bool) (func(), func()) {
	t.Helper()
	received, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.heldToken = token
	o.onHeld = func(w http.ResponseWriter, r *http.Request) {
		close(received)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		case <-time.After(15 * time.Second):
			return
		}
		if reject {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`))
		}
	}
	return func() {
		t.Helper()
		select {
		case <-received:
		case <-time.After(15 * time.Second):
			t.Fatal("FCM не получил запрос")
		}
	}, resume
}

func (o *pushFCMObserver) RetryFirst(token string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.retryFirst[token] = true
}

func (o *pushFCMObserver) Count(token string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.attempts[token])
}

func (o *pushFCMObserver) requireNotification(t *testing.T, token, id string, count int) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	ids := o.attempts[token]
	if len(ids) != count {
		t.Fatalf("ожидали %d попыток, получили %d", count, len(ids))
	}
	for _, current := range ids {
		if current == "" || current != id {
			t.Fatal("notificationId отсутствует или расходится с inbox либо первой попыткой")
		}
	}
}

func pushFCMNotifyEnv(t *testing.T, endpoint string) []string {
	t.Helper()
	result := []string{
		"NOTIFY_PUSH_ALLOWED_SCOPES=friendsheep-test:test",
		"NOTIFY_PUSH_ENCRYPTION_KEY_ID=fcm-server-1",
		"NOTIFY_FCM_ENABLED=true",
		"PUSH_TEST_FCM_URL=" + endpoint,
	}
	for _, name := range []string{"NOTIFY_PUSH_ENCRYPTION_KEY", "NOTIFY_PUSH_TOKEN_FINGERPRINT_KEY", "NOTIFY_PUSH_OPERATION_FINGERPRINT_KEY"} {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			t.Fatal(err)
		}
		result = append(result, name+"="+base64.RawURLEncoding.EncodeToString(key))
	}
	return result
}
