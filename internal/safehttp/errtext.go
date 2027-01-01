package safehttp

import (
	"errors"
	"net/url"
)

// WithoutURL drops the address that Go puts in front of an HTTP client or URL
// error. An address can carry what a person searched for, the signature of a
// download or a webhook's secret, and error texts end up in logs, alerts and
// the database. What went wrong stays, and still matches with errors.Is.
func WithoutURL(err error) error {
	var ue *url.Error
	for errors.As(err, &ue) {
		err = ue.Err
	}
	return err
}
