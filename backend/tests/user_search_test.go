package tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"friendship/handlers"
	"friendship/middlewares"
	"friendship/models"
	"friendship/routes"
	"friendship/services/users"
	"friendship/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func userSearchDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newProfileStoreDB(t)
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	return db
}

func seedUserSearch(t *testing.T, db *gorm.DB) {
	t.Helper()
	for i, row := range []struct{ name, us, mode string }{
		{"Alice", "alice_viewer", "open"},
		{"Alice", "alice_private", "closed"},
		{"Maria Alice", "xalice", "open"},
		{"Alice Smith", "alice_smith", "custom"},
		{"Alicea", "alicea", ""},
		{"Alice", "somebody", "custom"},
		{"ALICE", "another", ""},
		{"Other Person", "alice", "open"},
		{"Xalice", "alicezsmith", "open"},
		{"Алиса Тест", "alisa", ""},
	} {
		user := models.User{ID: uint(i + 1), Name: row.name, Us: row.us, Password: "hidden", Email: row.us + "@example.org"}
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
		if row.mode != "" {
			if err := db.Create(&models.UserPrivacy{UserID: user.ID, Mode: row.mode, VisibleStatistics: []string{}}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestUserSearchRankingAndPrivacy(t *testing.T) {
	db := userSearchDB(t)
	seedUserSearch(t, db)
	// Имитируем неизвестный режим из будущей версии схемы.
	if err := db.Exec("PRAGMA ignore_check_constraints = ON").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.User{ID: 11, Name: "Alice", Us: "alice_future", Password: "hidden", Email: "future@example.org"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.UserPrivacy{UserID: 11, Mode: "future"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("PRAGMA ignore_check_constraints = OFF").Error; err != nil {
		t.Fatal(err)
	}
	checkUserSearchRanking(t, db)
}

func TestUserSearchPostgres(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("FRIENDSHEEP_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("FRIENDSHEEP_TEST_POSTGRES_DSN не задан")
	}
	db := newPostgresGroupServiceDB(t, dsn)
	if err := db.AutoMigrate(&models.UserPrivacy{}); err != nil {
		t.Fatal(err)
	}
	seedUserSearch(t, db)
	checkUserSearchRanking(t, db)
}

func checkUserSearchRanking(t *testing.T, db *gorm.DB) {
	t.Helper()
	service := users.NewSearchService(users.NewGORMSearchStore(db))
	// Встроенная функция lower в SQLite меняет регистр только для ASCII.
	cyrillic := "Алиса"
	if db.Dialector.Name() == "postgres" {
		cyrillic = "аЛиСа"
	}
	for _, tc := range []struct {
		q           string
		page, limit int
		want        []uint
		more        bool
	}{
		{"aLiCe", 1, 3, []uint{2, 6, 7}, true},
		{"aLiCe", 2, 3, []uint{5, 4, 9}, true},
		{"aLiCe", 3, 3, []uint{3}, false},
		{"aLiCe", 4, 3, nil, false},
		{"  @ALiCe  ", 1, 20, []uint{8, 5, 4, 9, 2, 3}, false},
		{"@alice_s", 1, 20, []uint{4}, false},
		{"@alice_private", 1, 20, []uint{2}, false},
		{"@alice_viewer", 1, 20, nil, false},
		{"@a%l'i<c>e", 1, 1, []uint{8}, true},
		{"A%li\x00c<>e", 1, 2, []uint{2, 6}, true},
		{cyrillic, 1, 1, []uint{10}, false},
	} {
		got, err := service.Search(context.Background(), 1, tc.q, tc.page, tc.limit)
		if err != nil {
			t.Fatalf("q=%q: %v", tc.q, err)
		}
		var ids []uint
		for _, item := range got.Items {
			ids = append(ids, item.ID)
			if item.IsPrivate != (item.ID == 2) {
				t.Errorf("q=%q id=%d: unexpected isPrivate=%t", tc.q, item.ID, item.IsPrivate)
			}
		}
		if got.Items == nil || !slices.Equal(ids, tc.want) || got.Page != tc.page || got.Limit != tc.limit || got.HasMore != tc.more {
			t.Errorf("q=%q page=%d: got %+v, want IDs %v, hasMore=%v", tc.q, tc.page, got, tc.want, tc.more)
		}
	}
}

func TestUserSearchValidationAndCancellation(t *testing.T) {
	service := users.NewSearchService(users.NewGORMSearchStore(userSearchDB(t)))
	if _, err := service.Search(context.Background(), 0, "alice", 1, 20); !errors.Is(err, users.ErrUnauthenticated) {
		t.Errorf("anonymous search: %v", err)
	}
	for _, q := range []string{strings.Repeat("я", 100), "@" + strings.Repeat("a", 32)} {
		if _, err := service.Search(context.Background(), 1, q, 10000, 100); err != nil {
			t.Errorf("valid boundary q=%q: %v", q, err)
		}
	}
	for _, q := range []string{"", " ", "@", "%;<>{}", "@%\x00", "\xffalice", strings.Repeat("%", 512) + "a", strings.Repeat("я", 101), "@" + strings.Repeat("a", 33)} {
		if _, err := service.Search(context.Background(), 1, q, 1, 20); !errors.Is(err, users.ErrInvalidSearch) {
			t.Errorf("q=%q: %v", q, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.Search(ctx, 1, "Alice", 1, 20); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled search: %v", err)
	}
}

func TestUserSearchHTTP(t *testing.T) {
	db := userSearchDB(t)
	seedUserSearch(t, db)
	router := gin.New()
	jwt := utils.NewJWTUtils("test-secret")
	token := mustAccessToken(t, 1, "session-1", jwt)
	sessions := &authSessionReaderStub{active: true}
	auth := middlewares.NewAuthMiddleware(jwt, sessions).RequireAuth()
	stats := &profileStatisticsStub{}
	profiles := users.NewProfileService(users.NewGORMProfileStore(&testPostgresRepository{db: db}), stats)
	routes.RegisterUserProfileRoutes(router, handlers.NewUserProfileHandler(profiles), auth)
	routes.RegisterUserSearchRoutes(router, handlers.NewUserSearchHandler(users.NewSearchService(users.NewGORMSearchStore(db))), auth)
	request := func(query, accessToken string, status int) *httptest.ResponseRecorder {
		t.Helper()
		res := performRouteRequest(router, http.MethodGet, "/api/v2/users/search?"+query, accessToken)
		if res.Code != status {
			t.Fatalf("%q: got %d %s, want %d", query, res.Code, res.Body, status)
		}
		return res
	}
	request("q=alice", "", 401)
	sessions.active = false
	request("q=alice", token, 401)
	sessions.active = true
	for _, query := range []string{"", "q=%40", "q=%25", "q=alice&page=0", "q=alice&page=10001", "q=alice&limit=-1", "q=alice&limit=101", "q=alice&limit=x", "q=a&q=b", "q=a&limit=1&limit=2", "q=a%zz"} {
		request(query, token, 400)
	}
	res := request("q=%40alice_s", token, 200)
	if res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing Cache-Control: no-store")
	}
	var result struct {
		Items       []map[string]any
		Page, Limit int
		HasMore     *bool
	}
	decoder := json.NewDecoder(res.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Page != 1 || result.Limit != 20 || result.HasMore == nil || *result.HasMore || len(result.Items) != 1 {
		t.Fatalf("unexpected page: %+v", result)
	}
	item := result.Items[0]
	if len(item) != 5 || item["isPrivate"] != false || item["id"] != float64(4) || item["name"] != "Alice Smith" || item["us"] != "alice_smith" || item["image"] != models.DefaultUserImage {
		t.Fatalf("unexpected search fields: %v", item)
	}
	res = request("q=%40alice_private", token, 200)
	result.Items = nil
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || len(result.Items) != 1 {
		t.Fatalf("private search result: %+v, %v", result, err)
	}
	private := result.Items[0]
	if len(private) != 5 || private["isPrivate"] != true || private["id"] != float64(2) || private["name"] != "Alice" || private["us"] != "alice_private" || private["image"] != models.DefaultUserImage {
		t.Fatalf("unexpected private search fields: %v", private)
	}
	for _, path := range []string{"/api/v2/users/2", "/api/v2/users/@alice_private"} {
		profile := performRouteRequest(router, http.MethodGet, path, token)
		if profile.Code != http.StatusForbidden || !strings.Contains(profile.Body.String(), "profile_closed") || stats.calls != 0 {
			t.Fatalf("%s: %d %s, statistics calls=%d", path, profile.Code, profile.Body, stats.calls)
		}
	}
	res = request("q=alice&page=2&limit=1", token, 200)
	var second users.SearchResult
	if err := json.Unmarshal(res.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Page != 2 || second.Limit != 1 || !second.HasMore || len(second.Items) != 1 || second.Items[0].ID != 6 {
		t.Fatalf("unexpected second page: %+v", second)
	}
}
