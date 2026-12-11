package webrpc

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestParseExternalPayeeAddress(t *testing.T) {
	const address = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	want := common.HexToAddress(address)
	for _, tc := range []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "checksummed", input: address},
		{name: "lowercase with whitespace", input: " " + strings.ToLower(address) + "\n"},
		{name: "blank", wantErr: true},
		{name: "malformed", input: "0x123", wantErr: true},
		{name: "missing prefix", input: address[2:], wantErr: true},
		{name: "wrong checksum", input: "0x5AA" + address[5:], wantErr: true},
		{name: "zero", input: "0x" + strings.Repeat("0", 40), wantErr: true},
		{name: "private key length", input: "0x" + strings.Repeat("1", 64), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseExternalPayeeAddress(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error for %q", tc.input)
				}
				return
			}
			if err != nil || got != want {
				t.Fatalf("got %s, %v, want %s", got, err, want)
			}
		})
	}
}
