package keysmith

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedactGrantSecrets(t *testing.T) {
	const token = "super-secret-grant-token"

	plain := "pull failed: dial tcp 127.0.0.1:443"
	require.Equal(t, plain, Redact(plain))
	require.Equal(t, "Invalid FOC grant: grant is not base64url", Redact("Invalid FOC grant: grant is not base64url"))

	quoted := `parse "https://FOC Grant:` + token + `@sp.example/download": net/url: invalid userinfo`
	require.NotContains(t, Redact(quoted), token)
	require.Contains(t, Redact(quoted), "FOC Grant:***@sp.example/download")

	encoded := `Get "https://FOC%20Grant:` + token + `@sp.example/x?foc_grant=` + token + `&ok=1": dial`
	got := Redact(encoded)
	require.NotContains(t, got, token)
	require.Contains(t, got, "FOC%20Grant:***@sp.example/x?foc_grant=***&ok=1")

	require.Equal(t, "https://sp.example:443/piece", Redact("https://sp.example:443/piece"))
	require.Equal(t, "see https://example.com for details", Redact("see https://example.com for details"))

	spaced := "https://FOC Grant:" + token + "@sp.example/download failed"
	require.NotContains(t, Redact(spaced), token)
	require.Contains(t, Redact(spaced), "https://FOC Grant:***@sp.example/download failed")

	two := "https://example.com/a then https://user:" + token + "@other/b"
	require.Equal(t, "https://example.com/a then https://user:***@other/b", Redact(two))

	require.NotContains(t, Redact("FOC-Grant "+token), token)
	require.Contains(t, Redact("FOC-Grant "+token), "FOC-Grant ***")
	require.NotContains(t, Redact("Cookie: FOC%20Grant="+token+"; other=1"), token)

	encodedKey := "Get \"https://sp.example/download?foc%5Fgrant=" + token + "&ok=1\": dial"
	got = Redact(encodedKey)
	require.NotContains(t, got, token)
	require.Contains(t, got, "foc%5Fgrant=***")

	// U+0130 lowercases to a longer UTF-8 sequence. Offsets must come from the original bytes.
	shifted := strings.Repeat("İ", 40) + " ?foc_grant=" + token + " tail"
	got = Redact(shifted)
	require.NotContains(t, got, token)
	require.Contains(t, got, "foc_grant=***")

	scheme := strings.Repeat("İ", 40) + " FOC-Grant " + token
	got = Redact(scheme)
	require.NotContains(t, got, token)
	require.Contains(t, got, "FOC-Grant ***")
}
