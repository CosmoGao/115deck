//go:build !linux && !darwin

package download

import "errors"

func renameNoReplace(from, to string) error {
	return errors.New("atomic no-replace rename unavailable; retaining verified part")
}
