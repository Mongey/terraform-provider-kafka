package kafka

import (
	"context"
	"testing"

	"github.com/IBM/sarama"
)

func TestWaitForACLInvalidatesStaleRefill(t *testing.T) {
	acl := StringlyTypedACL{
		ACL:      ACL{Principal: "User:Alice", Host: "*", Operation: "Write", PermissionType: "Allow"},
		Resource: Resource{Type: "Topic", Name: "orders", PatternTypeFilter: "Literal"},
	}
	present := &sarama.DescribeAclsResponse{Version: 1, ResourceAcls: []*sarama.ResourceAcls{{
		Resource: sarama.Resource{ResourceType: sarama.AclResourceTopic, ResourceName: "orders", ResourcePatternType: sarama.AclPatternLiteral},
		Acls:     []*sarama.Acl{{Principal: "User:Alice", Host: "*", Operation: sarama.AclOperationWrite, PermissionType: sarama.AclPermissionAllow}},
	}}}
	missing := &sarama.DescribeAclsResponse{Version: 1}

	for _, tc := range []struct {
		name        string
		wantVisible bool
		stale       *sarama.DescribeAclsResponse
		verified    *sarama.DescribeAclsResponse
	}{
		{name: "create", wantVisible: true, stale: missing, verified: present},
		{name: "delete", wantVisible: false, stale: present, verified: missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mock := newACLWaitTestClient(t,
				tc.stale, missing, missing, missing, missing,
				tc.verified,
				tc.verified, missing, missing, missing, missing,
			)
			if err := client.InvalidateACLCache(); err != nil {
				t.Fatal(err)
			}
			// A refresh can refill the invalidated cache before the mutation propagates.
			resources, err := client.ListACLs()
			if err != nil {
				t.Fatal(err)
			}
			if got := len(resources) > 0; got == tc.wantVisible {
				t.Fatal("initial list did not contain stale state")
			}
			if err := waitForACL(context.Background(), client, acl, tc.wantVisible); err != nil {
				t.Fatal(err)
			}

			resources, err = client.ListACLs()
			if err != nil {
				t.Fatal(err)
			}
			if got := len(resources) > 0; got != tc.wantVisible {
				t.Fatalf("cached ACL visibility = %t, want %t", got, tc.wantVisible)
			}
			requests := describeRequests(mock)
			if len(requests) != 11 {
				t.Fatalf("got %d DescribeAcls requests, want one exact observation and two five-request list refills", len(requests))
			}
			if requests[5].ResourceName == nil || *requests[5].ResourceName != acl.Name {
				t.Fatalf("verification request was not exact: %+v", requests[5].AclFilter)
			}
			if _, err := client.ListACLs(); err != nil {
				t.Fatal(err)
			}
			if got := len(describeRequests(mock)); got != 11 {
				t.Fatalf("warm cache issued extra DescribeAcls requests: got %d total, want 11", got)
			}
		})
	}
}
