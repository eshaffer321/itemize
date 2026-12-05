package credentials

import (
	"errors"

	"github.com/zalando/go-keyring"
)

type zalandoKeyring struct{}

func newZalandoKeyring() Keyring {
	return zalandoKeyring{}
}

func (zalandoKeyring) Get(service, user string) (string, error) {
	val, err := keyring.Get(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrKeyringNotFound
	}
	return val, err
}

func (zalandoKeyring) Set(service, user, secret string) error {
	return keyring.Set(service, user, secret)
}

func (zalandoKeyring) Delete(service, user string) error {
	err := keyring.Delete(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return ErrKeyringNotFound
	}
	return err
}
