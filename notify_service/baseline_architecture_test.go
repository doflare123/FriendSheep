package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLegacyMonolithCouplingArtifactsAreRemoved(t *testing.T) {
	t.Parallel()

	root := notifyServiceRoot(t)
	legacyPaths := []string{
		"schedulers",
		filepath.Join("models", "sessions"),
		filepath.Join("models", "users.go"),
		filepath.Join("models", "groups"),
		filepath.Join("utils", "jwt.go"),
		filepath.Join("middleware", "jwt.go"),
	}

	for _, relativePath := range legacyPaths {
		relativePath := relativePath
		t.Run(relativePath, func(t *testing.T) {
			_, err := os.Stat(filepath.Join(root, relativePath))
			if err == nil {
				t.Fatalf("устаревший артефакт со связью с монолитом всё ещё существует: %s", relativePath)
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("не удалось проверить %s: %v", relativePath, err)
			}
		})
	}
}

func TestLocalEnvIsIgnoredAndUntracked(t *testing.T) {
	t.Parallel()

	root := notifyServiceRoot(t)
	git := func(args ...string) string {
		t.Helper()
		safe := "safe.directory=" + filepath.ToSlash(filepath.Dir(root))
		cmd := exec.Command("git", append([]string{"-c", safe}, args...)...)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("проверка .env через git %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(out))
	}
	if git("ls-files", "--cached", "--", ".env") != "" {
		t.Fatal("локальный .env не должен отслеживаться Git")
	}
	// Проверяем правило даже в чистом каталоге, где локальный файл отсутствует.
	rule := git("check-ignore", "--no-index", "--verbose", "--", ".env")
	source, rest, _ := strings.Cut(rule, ":")
	_, pattern, _ := strings.Cut(rest, ":")
	if filepath.Base(source) != ".gitignore" || strings.HasPrefix(pattern, "!") {
		t.Fatal(".env должен исключаться правилом проекта в .gitignore")
	}
}

func TestCredentialFilesAreNotPresentInServiceTree(t *testing.T) {
	t.Parallel()

	root := notifyServiceRoot(t)
	secretPaths := []string{
		"firebase-credentials.json",
		filepath.Join("db", "key.json"),
	}

	for _, relativePath := range secretPaths {
		if _, err := os.Stat(filepath.Join(root, relativePath)); err == nil {
			t.Errorf("файл с учётными данными не должен находиться в notify_service: %s", relativePath)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("не удалось проверить %s: %v", relativePath, err)
		}
	}
}

func TestProductionCodeDoesNotReferenceDisabledLegacyRuntime(t *testing.T) {
	t.Parallel()

	root := notifyServiceRoot(t)
	forbidden := []string{
		"StartNotificationWorker",
		"notify_service/schedulers",
		"notify_service/models/sessions",
		"firebase.google.com",
		"jwt.NewWithClaims",
		"godotenv.Load",
	}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == ".cache" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, marker := range forbidden {
			if strings.Contains(string(contents), marker) {
				relativePath, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				t.Errorf("рабочий код %s ссылается на отключённый маркер устаревшего выполнения %q", relativePath, marker)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("не удалось проверить рабочий код: %v", err)
	}
}

func TestLegacyComposeKeepsNotifyServiceIsolated(t *testing.T) {
	t.Parallel()

	composePath := filepath.Join(filepath.Dir(notifyServiceRoot(t)), "docker", "docker-compose.override.yml")
	contents, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("не удалось прочитать устаревшую конфигурацию compose: %v", err)
	}
	var compose struct {
		Services struct {
			Notify struct {
				Environment map[string]string `yaml:"environment"`
				DependsOn   map[string]struct {
					Condition string `yaml:"condition"`
				} `yaml:"depends_on"`
				EnvFile yaml.Node `yaml:"env_file"`
				Volumes []string  `yaml:"volumes"`
			} `yaml:"notify_service"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(contents, &compose); err != nil {
		t.Fatal(err)
	}
	service := compose.Services.Notify
	if service.Environment["NOTIFY_DATABASE_URL"] == "" {
		t.Fatal("notify_service требует отдельный NOTIFY_DATABASE_URL")
	}
	if len(service.DependsOn) != 1 || service.DependsOn["notify_db"].Condition != "service_healthy" {
		t.Error("notify_service должен ожидать готовности только собственной БД notify_db")
	}
	if service.EnvFile.Kind != 0 {
		t.Error("notify_service не должен подключать env_file")
	}
	for _, mount := range service.Volumes {
		if strings.Contains(mount, "../notify_service/.env") {
			t.Error("notify_service не должен монтировать локальный .env")
		}
	}
}

func notifyServiceRoot(t *testing.T) string {
	t.Helper()

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("не удалось определить путь к тестовому файлу")
	}
	return filepath.Dir(currentFile)
}
