package credentials

import "sync"

// MemoryKeyring is an in-memory Keyring implementation for tests.
// Tests can inject errors via SetGetErr, SetSetErr, and SetDeleteErr to simulate
// keyring failures safely under concurrent access without touching a real OS keyring.
type MemoryKeyring struct {
	mu        sync.Mutex
	entries   map[string]map[string]string
	getErr    error
	setErr    error
	deleteErr error
}

// NewMemoryKeyring returns an empty thread-safe MemoryKeyring.
func NewMemoryKeyring() *MemoryKeyring {
	return &MemoryKeyring{
		entries: make(map[string]map[string]string),
	}
}

func (m *MemoryKeyring) SetGetErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getErr = err
}

func (m *MemoryKeyring) SetSetErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setErr = err
}

func (m *MemoryKeyring) SetDeleteErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteErr = err
}

func (m *MemoryKeyring) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.getErr != nil {
		return "", m.getErr
	}
	users, ok := m.entries[service]
	if !ok {
		return "", ErrKeyringNotFound
	}
	val, ok := users[user]
	if !ok {
		return "", ErrKeyringNotFound
	}
	return val, nil
}

func (m *MemoryKeyring) Set(service, user, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.setErr != nil {
		return m.setErr
	}
	if m.entries[service] == nil {
		m.entries[service] = make(map[string]string)
	}
	m.entries[service][user] = secret
	return nil
}

func (m *MemoryKeyring) Delete(service, user string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.deleteErr != nil {
		return m.deleteErr
	}
	users, ok := m.entries[service]
	if !ok {
		return ErrKeyringNotFound
	}
	if _, exists := users[user]; !exists {
		return ErrKeyringNotFound
	}
	delete(users, user)
	return nil
}
