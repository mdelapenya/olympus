package slackwire

import (
	"errors"
	"io"
	"net/http"
	"regexp"
)

var channel = regexp.MustCompile(`^[CG][A-Z0-9]+$`)

func ValidChannel(id string) bool { return channel.MatchString(id) }

func Client(base *http.Client) *http.Client {
	client := http.Client{}
	if base != nil {
		client = *base
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func ReadResponse(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("Slack response exceeds limit")
	}
	return data, err
}
