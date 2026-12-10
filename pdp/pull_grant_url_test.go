package pdp

import (
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWithFOCGrantUserinfoRoundTrip(t *testing.T) {
	token := base64.RawURLEncoding.EncodeToString([]byte("presentation"))
	raw, err := WithFOCGrantUserinfo("https://sp.example/download/cid", token)
	require.NoError(t, err)

	clean, user, err := SplitPullGrantURL(raw)
	require.NoError(t, err)
	require.Equal(t, "https://sp.example/download/cid", clean)
	require.NotNil(t, user)
	require.Equal(t, "FOC Grant", user.Username())
	pass, ok := user.Password()
	require.True(t, ok)
	require.Equal(t, token, pass)

	kept, err := WithFOCGrantUserinfo(raw, "other-token")
	require.NoError(t, err)
	require.Equal(t, raw, kept)

	require.NotContains(t, RedactPullSourceURL(raw), token)
	require.Contains(t, RedactPullSourceURL(raw), "FOC%20Grant@")
}

func TestPullGrantUserinfoIsBasicAuth(t *testing.T) {
	token := base64.RawURLEncoding.EncodeToString([]byte("presentation"))
	var gotUser, gotPass string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPass, _ = r.BasicAuth()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	raw, err := WithFOCGrantUserinfo(srv.URL+"/download/cid", token)
	require.NoError(t, err)
	clean, user, err := SplitPullGrantURL(raw)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodGet, clean, nil)
	require.NoError(t, err)
	req.URL.User = user
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	require.Equal(t, "FOC Grant", gotUser)
	require.Equal(t, token, gotPass)
}

func TestValidatePullSourceURLGrantUserinfo(t *testing.T) {
	token := base64.RawURLEncoding.EncodeToString([]byte("presentation"))
	raw, err := WithFOCGrantUserinfo("https://sp.example/download/cid", token)
	require.NoError(t, err)
	require.NoError(t, ValidatePullSourceURL(raw))
	require.ErrorContains(t, ValidatePullSourceURL("https://alice:secret@sp.example/download/cid"), "not an FOC grant")
	require.NotContains(t, ValidatePullSourceURL("https://alice:secret@sp.example/download/cid").Error(), "secret")
}

func TestGrantIsAbsentFromURLErrors(t *testing.T) {
	const token = "super-secret-grant-token"
	malformed := []string{
		"https://FOC%20Grant:" + token + "@sp.example/%zz",
		"https://FOC Grant:" + token + "@sp.example/download",
		"https://FOC%20Grant:" + token + "@sp.example/\n",
	}
	for i, raw := range malformed {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			_, _, err := SplitPullGrantURL(raw)
			require.Error(t, err)
			require.NotContains(t, err.Error(), token)

			_, err = WithFOCGrantUserinfo(raw, token)
			require.Error(t, err)
			require.NotContains(t, err.Error(), token)

			err = ValidatePullSourceURL(raw)
			require.Error(t, err)
			require.NotContains(t, err.Error(), token)

			require.NotContains(t, RedactPullSourceURL(raw), token)
		})
	}
	queryURL := "https://sp.example/download?foc_grant=" + token + "&ok=1"
	require.NotContains(t, RedactPullSourceURL(queryURL), token)
	require.NotContains(t, RedactPullSourceURL(queryURL), "foc_grant")
	encodedQuery := "https://sp.example/download?foc%5Fgrant=" + token + "&ok=1"
	require.NotContains(t, RedactPullSourceURL(encodedQuery), token)
	require.NotContains(t, RedactPullSourceURL(encodedQuery), "foc")

	reqErr := &url.Error{
		Op:  "Get",
		URL: "https://sp.example/download?foc_grant=" + token + "&x=1",
		Err: &net.OpError{Op: "dial", Err: timeoutNetErr{}},
	}
	cleaned := RedactError(reqErr)
	require.NotContains(t, cleaned.Error(), token)
	require.Contains(t, cleaned.Error(), "foc_grant=***")
	var netErr net.Error
	require.ErrorAs(t, cleaned, &netErr)
	require.True(t, netErr.Timeout())
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }
