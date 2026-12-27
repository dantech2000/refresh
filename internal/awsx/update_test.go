package awsx

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks/types"
)

func TestMatchesUpdate(t *testing.T) {
	if MatchesUpdate("a", nil) {
		t.Fatal("accepted missing update")
	}
	for _, id := range []*string{nil, aws.String(""), aws.String("b"), aws.String("a")} {
		for _, status := range []types.UpdateStatus{"", types.UpdateStatusSuccessful, types.UpdateStatusInProgress, "FutureStatus"} {
			u := &types.Update{Id: id, Status: status}
			want := aws.ToString(id) == "a" && status != ""
			if MatchesUpdate("a", u) != want || MatchesUpdate("", u) {
				t.Fatalf("id %q status %q", aws.ToString(id), status)
			}
		}
	}
}
