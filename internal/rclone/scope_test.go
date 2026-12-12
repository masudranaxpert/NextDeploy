package rclone

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHasFullDriveScope(t *testing.T) {
	cases := map[string]bool{
		"": true,
		"https://www.googleapis.com/auth/drive https://www.googleapis.com/auth/userinfo.email": true,
		"https://www.googleapis.com/auth/userinfo.email openid":                                false,
		"https://www.googleapis.com/auth/drive.file":                                           false,
	}
	for scope, want := range cases {
		if got := hasFullDriveScope(scope); got != want {
			t.Errorf("hasFullDriveScope(%q) = %v, want %v", scope, got, want)
		}
	}
}

func TestGetGoogleDriveAboutInfo_ScopeValidation(t *testing.T) {
	tokenJSON := `{"access_token":"ya29.test-token","expiry":"2099-01-01T00:00:00Z"}`
	origDriveBase := googleDriveAPIBase
	origOAuthBase := googleOAuth2APIBase
	t.Cleanup(func() {
		googleDriveAPIBase = origDriveBase
		googleOAuth2APIBase = origOAuthBase
	})

	t.Run("rejects 403 insufficientPermissions immediately without tokeninfo fallback", func(t *testing.T) {
		tokeninfoCalled := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/tokeninfo" {
				tokeninfoCalled = true
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"email":"u@example.com"}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Insufficient Permission","errors":[{"reason":"insufficientPermissions"}]}}`))
		}))
		defer srv.Close()

		googleDriveAPIBase = srv.URL
		googleOAuth2APIBase = srv.URL

		_, _, err := GetGoogleDriveAboutInfo(context.Background(), "cid", "csec", tokenJSON)
		if !errors.Is(err, ErrDriveScopeMissing) {
			t.Fatalf("expected ErrDriveScopeMissing, got %v", err)
		}
		if tokeninfoCalled {
			t.Fatal("tokeninfo must not be called when Drive API explicitly rejects scope")
		}
	})

	t.Run("rate limit fallback rejects tokeninfo missing Drive scope", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/tokeninfo" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"email":"u@example.com","scope":"https://www.googleapis.com/auth/userinfo.email openid"}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Rate Limit Exceeded","errors":[{"reason":"rateLimitExceeded"}]}}`))
		}))
		defer srv.Close()

		googleDriveAPIBase = srv.URL
		googleOAuth2APIBase = srv.URL

		_, _, err := GetGoogleDriveAboutInfo(context.Background(), "cid", "csec", tokenJSON)
		if !errors.Is(err, ErrDriveScopeMissing) {
			t.Fatalf("expected ErrDriveScopeMissing, got %v", err)
		}
	})

	t.Run("rate limit fallback accepts tokeninfo with full Drive scope", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/tokeninfo" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"email":"u@example.com","scope":"https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/drive"}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Rate Limit Exceeded","errors":[{"reason":"rateLimitExceeded"}]}}`))
		}))
		defer srv.Close()

		googleDriveAPIBase = srv.URL
		googleOAuth2APIBase = srv.URL

		info, _, err := GetGoogleDriveAboutInfo(context.Background(), "cid", "csec", tokenJSON)
		if err != nil {
			t.Fatalf("expected success when tokeninfo confirms full Drive scope, got %v", err)
		}
		if info.User.EmailAddress != "u@example.com" {
			t.Fatalf("expected email u@example.com, got %q", info.User.EmailAddress)
		}
	})
}
