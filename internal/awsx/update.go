package awsx

import "github.com/aws/aws-sdk-go-v2/service/eks/types"

// MatchesUpdate rejects partial or unrelated DescribeUpdate answers.
// A status is evidence only for the update that the caller requested.
func MatchesUpdate(id string, u *types.Update) bool {
	return id != "" && u != nil && u.Id != nil && *u.Id == id && u.Status != ""
}
