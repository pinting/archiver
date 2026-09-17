package remote

import "errors"

// asAPIError is a small helper around errors.As for anonymous interfaces.
func asAPIError(err error, target *interface{ ErrorCode() string }) bool {
	var api interface{ ErrorCode() string }
	if errors.As(err, &api) {
		*target = api
		return true
	}
	return false
}
