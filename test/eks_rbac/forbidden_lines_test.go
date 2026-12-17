// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package eks_rbac

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestForbiddenLines(t *testing.T) {
	raw := []byte(`plain ok line
E1207 configmaps "x" is forbidden: User "system:serviceaccount:amazon-cloudwatch:cloudwatch-agent" cannot get resource "configmaps"
{"level":"error","error":"configmaps \"x\" is forbidden: User \"system:serviceaccount:amazon-cloudwatch:cloudwatch-agent\" cannot update"}
pods is forbidden: User "system:serviceaccount:kube-system:other" cannot list
`)
	got := forbiddenLines(raw)
	assert.Len(t, got, 2, "plain and JSON-escaped denials in the agent namespace match; other namespaces do not")
	assert.Empty(t, forbiddenLines(nil))
}
