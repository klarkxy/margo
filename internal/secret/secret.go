package secret

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/zalando/go-keyring"
)

const serviceName = "margo"

var ErrNotFound = errors.New("provider API key not found in the OS credential store")

type backend interface {
	Get(service, user string) (string, error)
	Set(service, user, key string) error
	Delete(service, user string) error
}

type keyringBackend struct{}

func (keyringBackend) Get(service, user string) (string, error) {
	key, err := keyring.Get(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	return key, err
}

func (keyringBackend) Set(service, user, key string) error {
	return keyring.Set(service, user, key)
}

func (keyringBackend) Delete(service, user string) error {
	if err := keyring.Delete(service, user); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}

type memoryBackend struct {
	mu           sync.RWMutex
	keys         map[string]string
	deleteErrors map[string]error
}

func newMemoryBackend() *memoryBackend {
	return &memoryBackend{keys: map[string]string{}}
}

func memoryKey(service, user string) string {
	return service + "\x00" + user
}

func (m *memoryBackend) Get(service, user string) (string, error) {
	m.mu.RLock()
	key, ok := m.keys[memoryKey(service, user)]
	m.mu.RUnlock()
	if !ok {
		return "", ErrNotFound
	}
	return key, nil
}

func (m *memoryBackend) Set(service, user, key string) error {
	m.mu.Lock()
	m.keys[memoryKey(service, user)] = key
	m.mu.Unlock()
	return nil
}

func (m *memoryBackend) Delete(service, user string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.deleteErrors[memoryKey(service, user)]; err != nil {
		return err
	}
	delete(m.keys, memoryKey(service, user))
	return nil
}

var currentBackend struct {
	sync.RWMutex
	backend backend
}

func init() {
	currentBackend.backend = keyringBackend{}
}

func UseMemoryForTest(t testing.TB) {
	if t != nil {
		t.Helper()
	}
	if !testing.Testing() {
		panic("secret.UseMemoryForTest is only available in tests")
	}
	currentBackend.Lock()
	currentBackend.backend = newMemoryBackend()
	currentBackend.Unlock()
}

// SetDeleteErrorForTest injects a provider deletion failure into the test
// memory store only. Passing nil allows an explicit retry to succeed.
func SetDeleteErrorForTest(t testing.TB, provider string, err error) {
	t.Helper()
	if !testing.Testing() {
		panic("secret.SetDeleteErrorForTest is only available in tests")
	}
	m := activeBackend().(*memoryBackend)
	key := memoryKey(serviceName, userName(provider))
	m.mu.Lock()
	if m.deleteErrors == nil {
		m.deleteErrors = make(map[string]error)
	}
	old := m.deleteErrors[key]
	m.deleteErrors[key] = err
	m.mu.Unlock()
	t.Cleanup(func() { m.mu.Lock(); m.deleteErrors[key] = old; m.mu.Unlock() })
}

func activeBackend() backend {
	currentBackend.RLock()
	b := currentBackend.backend
	currentBackend.RUnlock()
	if testing.Testing() {
		if _, ok := b.(*memoryBackend); !ok {
			panic("test resolved the real OS credential store; use secret.UseMemoryForTest")
		}
	}
	return b
}

func userName(provider string) string {
	return "provider:" + provider
}

func githubUserName(login string) string {
	return "github:" + strings.ToLower(strings.TrimSpace(login))
}

func Get(provider string) (string, error) {
	return activeBackend().Get(serviceName, userName(provider))
}

func Set(provider, key string) error {
	return activeBackend().Set(serviceName, userName(provider), key)
}

func Delete(provider string) error {
	return activeBackend().Delete(serviceName, userName(provider))
}

func GetGitHub(login string) (string, error) {
	if strings.TrimSpace(login) == "" {
		return "", ErrNotFound
	}
	return activeBackend().Get(serviceName, githubUserName(login))
}

func SetGitHub(login, token string) error {
	login = strings.TrimSpace(login)
	token = strings.TrimSpace(token)
	if login == "" {
		return errors.New("GitHub login must not be empty")
	}
	if token == "" {
		return errors.New("GitHub token must not be empty")
	}
	return activeBackend().Set(serviceName, githubUserName(login), token)
}

func DeleteGitHub(login string) error {
	if strings.TrimSpace(login) == "" {
		return nil
	}
	return activeBackend().Delete(serviceName, githubUserName(login))
}
