package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/nizarcan/aisk/internal/provider"
)

// ValidateWebhookURL checks a webhook URL. The error never contains the URL,
// which is a secret.
func ValidateWebhookURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("not an http(s) URL")
	}
	return nil
}

var webhookClient = &http.Client{
	Timeout: 20 * time.Second,
	// A redirect (to a login page, say) means the message was not accepted.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Webhook returns a sender for a Mattermost incoming webhook. Errors never
// contain the URL.
func Webhook(hookURL string) func(ctx context.Context, text string) error {
	return func(ctx context.Context, text string) error {
		body, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, hookURL, bytes.NewReader(body))
		if err != nil {
			return errors.New("webhook: invalid URL")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", provider.GetUserAgent())
		resp, err := webhookClient.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return fmt.Errorf("webhook: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			return fmt.Errorf("webhook: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(detail))
		}
		return nil
	}
}
