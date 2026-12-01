package webrpc

import (
	"errors"
	"strings"
	"testing"
)

func TestRetargetPassKeepsGoingAfterOneDataSetFails(t *testing.T) {
	result := &PDPPayeeRetargetResult{
		Submitted: []string{},
		Failed:    []PDPPayeeRetargetFailure{},
	}

	recordRetargetFailure(result, 1144, errors.New("execution reverted: LockupNotSettledRateChangeNotAllowed"))
	result.Submitted = append(result.Submitted, "0xabc")
	recordRetargetFailure(result, 184, errors.New(strings.Repeat("RailInactiveOrSettled ", 40)))

	if len(result.Submitted) != 1 || result.Submitted[0] != "0xabc" {
		t.Fatalf("submitted = %#v", result.Submitted)
	}
	if len(result.Failed) != 2 {
		t.Fatalf("failed = %#v", result.Failed)
	}
	if result.Failed[0].DataSetID != 1144 || result.Failed[1].DataSetID != 184 {
		t.Fatalf("failed ids = %#v", result.Failed)
	}
	if len(result.Failed[1].Error) != 300 {
		t.Fatalf("error length = %d", len(result.Failed[1].Error))
	}
}
