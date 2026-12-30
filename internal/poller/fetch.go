package poller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/Atrabilis/api-poller/internal/config"
)

// fetch makes one request of input and returns the body, read whole so the
// readings output can keep it as received. empty is true when the status is
// one of response.empty_status.
//
// ${VAR} references in requestURL are resolved here and nowhere else: callers
// keep the unresolved URL, and errors name the variable instead of its value.
func fetch(ctx context.Context, input config.Input, requestURL, requestBody string) (body []byte, empty bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, input.Request.Timeout)
	defer cancel()

	target, secrets, err := expandURL(requestURL)
	if err != nil {
		return nil, false, err
	}

	var reader io.Reader
	if requestBody != "" {
		reader = strings.NewReader(requestBody)
	}
	req, err := http.NewRequestWithContext(ctx, input.Request.Method, target, reader)
	if err != nil {
		return nil, false, secrets.mask(fmt.Errorf("build request: %w", err))
	}
	for key, value := range input.Request.Headers {
		req.Header.Set(key, expandEnv(value))
	}

	client := http.DefaultClient
	if len(secrets) > 0 {
		client = &http.Client{CheckRedirect: sameServer}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, secrets.mask(fmt.Errorf("execute request: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()

	if slices.Contains(input.Response.EmptyStatus, resp.StatusCode) {
		return nil, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, false, secrets.mask(fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(errBody)))
	}
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, secrets.mask(fmt.Errorf("read response: %w", err))
	}
	return body, false, nil
}

// sameServer refuses redirects to another server or scheme: net/http sends
// the previous URL, secrets included, in the Referer header.
func sameServer(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	if req.URL.Host != first.Host || req.URL.Scheme != first.Scheme {
		return errors.New("redirect to another server refused: the URL carries a value from the environment")
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

var urlReference = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// secretValues maps the ${VAR} references of a URL to their values.
type secretValues map[string]string

// expandURL replaces the ${VAR} references of rawURL with environment
// variables, verbatim. A variable that is unset or empty is an error, as the
// request could only fail in a less clear way. A $ in any other form is kept:
// query strings use it ($filter=...).
func expandURL(rawURL string) (string, secretValues, error) {
	secrets := secretValues{}
	var missing []string
	expanded := urlReference.ReplaceAllStringFunc(rawURL, func(ref string) string {
		name := ref[2 : len(ref)-1]
		value := os.Getenv(name)
		if value == "" {
			missing = append(missing, name)
			return ref
		}
		secrets[ref] = value
		return value
	})
	if len(missing) > 0 {
		return "", nil, fmt.Errorf("request.url: env %s is empty", strings.Join(missing, ", "))
	}
	return expanded, secrets, nil
}

// mask replaces every value with its reference in the text of err.
func (s secretValues) mask(err error) error {
	if len(s) == 0 {
		return err
	}
	text := err.Error()
	for ref, value := range s {
		for _, form := range []string{value, url.QueryEscape(value), url.PathEscape(value)} {
			text = strings.ReplaceAll(text, form, ref)
		}
	}
	return errors.New(text)
}

// expandEnv resolves ${VAR_NAME} references in header values from the
// process environment, so secrets can live in the deployed .env file
// (same *_env indirection already used for storage credentials) instead of
// as plaintext in the committed YAML config.
func expandEnv(value string) string {
	return os.Expand(value, os.Getenv)
}
