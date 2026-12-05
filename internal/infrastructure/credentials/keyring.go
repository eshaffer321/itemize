package credentials

import "errors"

// ServiceName is the OS keyring service identifier used for all Itemize AI credentials.
const ServiceName = "itemize"

// ErrKeyringNotFound indicates that the requested entry does not exist in the OS keyring.
var ErrKeyringNotFound = errors.New("credential not found in keyring")

// Keyring is the minimal OS keyring interface used by Itemize's credential store.
// Concrete keyring libraries are wrapped behind this interface and must not leak
// into other packages.
type Keyring interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
	Delete(service, user string) error
}
