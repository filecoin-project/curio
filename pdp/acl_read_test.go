package pdp

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParsePieceRead(t *testing.T) {
	for _, tc := range []struct {
		read       string
		restricted bool
		invalid    bool
	}{
		{read: ""},
		{read: " \t "},
		{read: "public"},
		{read: " PUBLIC "},
		{read: "restricted", restricted: true},
		{read: " RESTRICTED ", restricted: true},
		{read: "\u2003ReStRiCtEd\u00a0", restricted: true},
		{read: "RESTR\u0130CTED", invalid: true},
		{read: "PUBL\u0130C", invalid: true},
		{read: "re\u017Ftricted", invalid: true},
		{read: "private", invalid: true},
		{read: "true", invalid: true},
		{read: "false", invalid: true},
	} {
		t.Run(strconv.Quote(tc.read), func(t *testing.T) {
			restricted, err := ParsePieceRead(tc.read)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.restricted, restricted)

			id := FWSSCreateIdentity{
				MetadataKeys:   []string{MetadataKeyACL},
				MetadataValues: []string{tc.read},
			}
			require.Equal(t, id.ReadRestricted(), restricted)
		})
	}
}
