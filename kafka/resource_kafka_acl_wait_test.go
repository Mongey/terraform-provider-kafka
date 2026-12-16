package kafka

import (
	"context"
	"strings"
	"testing"

	"github.com/IBM/sarama"
)

func newACLWaitTestClient(t *testing.T, describeResponses ...any) (*LazyClient, *sarama.MockBroker) {
	t.Helper()
	mock := sarama.NewMockBroker(t, 0)
	t.Cleanup(mock.Close)
	mock.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest":     sarama.NewMockMetadataResponse(t).SetBroker(mock.Addr(), mock.BrokerID()).SetController(mock.BrokerID()),
		"DescribeAclsRequest": sarama.NewMockSequence(describeResponses...),
	})
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V3_8_0_0
	cfg.ApiVersionsRequest = false
	cfg.Metadata.RefreshFrequency = 0
	cfg.Admin.Retry.Max = 0
	client, err := sarama.NewClient([]string{mock.Addr()}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	lazy := &LazyClient{inner: &Client{client: client, supportedAPIs: map[int]int{29: 1}}}
	lazy.once.Do(func() {})
	return lazy, mock
}

func describeRequests(mock *sarama.MockBroker) []*sarama.DescribeAclsRequest {
	var reqs []*sarama.DescribeAclsRequest
	for _, exchange := range mock.History() {
		if r, ok := exchange.Request.(*sarama.DescribeAclsRequest); ok {
			reqs = append(reqs, r)
		}
	}
	return reqs
}

func TestWaitForACLUsesExactDescribeFilter(t *testing.T) {
	type expectedFilter struct {
		resourceType sarama.AclResourceType
		pattern      sarama.AclResourcePatternType
		host         string
		operation    sarama.AclOperation
		permission   sarama.AclPermissionType
	}
	for _, tc := range []struct {
		name string
		acl  StringlyTypedACL
		want expectedFilter
	}{
		{
			name: "literal any host",
			acl: StringlyTypedACL{
				ACL:      ACL{Principal: "User:Alice", Host: "*", Operation: "Write", PermissionType: "Allow"},
				Resource: Resource{Type: "Topic", Name: "orders", PatternTypeFilter: "Literal"},
			},
			want: expectedFilter{sarama.AclResourceTopic, sarama.AclPatternLiteral, "*", sarama.AclOperationWrite, sarama.AclPermissionAllow},
		},
		{
			name: "prefixed specific host",
			acl: StringlyTypedACL{
				ACL:      ACL{Principal: "User:Bob", Host: "10.0.0.1", Operation: "Read", PermissionType: "Deny"},
				Resource: Resource{Type: "Group", Name: "svc-", PatternTypeFilter: "Prefixed"},
			},
			want: expectedFilter{sarama.AclResourceGroup, sarama.AclPatternPrefixed, "10.0.0.1", sarama.AclOperationRead, sarama.AclPermissionDeny},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			present := &sarama.DescribeAclsResponse{Version: 1, ResourceAcls: []*sarama.ResourceAcls{{
				Resource: sarama.Resource{ResourceType: tc.want.resourceType, ResourceName: tc.acl.Resource.Name, ResourcePatternType: tc.want.pattern},
				Acls:     []*sarama.Acl{{Principal: tc.acl.ACL.Principal, Host: tc.want.host, Operation: tc.want.operation, PermissionType: tc.want.permission}},
			}}}
			client, mock := newACLWaitTestClient(t, present)

			if err := waitForACLToBeVisible(context.Background(), client, tc.acl); err != nil {
				t.Fatalf("waitForACLToBeVisible: %v", err)
			}

			reqs := describeRequests(mock)
			if len(reqs) != 1 {
				t.Fatalf("got %d DescribeAcls requests, want exactly 1", len(reqs))
			}
			r := reqs[0]
			if r.Version != 1 {
				t.Errorf("DescribeAcls version = %d, want 1 (Kafka 4 rejects v0)", r.Version)
			}
			f := r.AclFilter
			if f.ResourceType != tc.want.resourceType ||
				f.ResourcePatternTypeFilter != tc.want.pattern ||
				f.Operation != tc.want.operation ||
				f.PermissionType != tc.want.permission ||
				f.ResourceName == nil || *f.ResourceName != tc.acl.Resource.Name ||
				f.Principal == nil || *f.Principal != tc.acl.ACL.Principal ||
				f.Host == nil || *f.Host != tc.want.host {
				t.Errorf("DescribeAcls filter is not an exact match for %s: %+v", tc.acl, f)
			}
		})
	}
}

func TestWaitForACLRetriesAndErrors(t *testing.T) {
	acl := StringlyTypedACL{
		ACL:      ACL{Principal: "User:Alice", Host: "*", Operation: "Write", PermissionType: "Allow"},
		Resource: Resource{Type: "Topic", Name: "orders", PatternTypeFilter: "Literal"},
	}
	missing := &sarama.DescribeAclsResponse{Version: 1}
	present := &sarama.DescribeAclsResponse{Version: 1, ResourceAcls: []*sarama.ResourceAcls{{
		Resource: sarama.Resource{ResourceType: sarama.AclResourceTopic, ResourceName: "orders", ResourcePatternType: sarama.AclPatternLiteral},
		Acls:     []*sarama.Acl{{Principal: "User:Alice", Host: "*", Operation: sarama.AclOperationWrite, PermissionType: sarama.AclPermissionAllow}},
	}}}
	// A different ACL on the same resource must not count as a match.
	otherACL := &sarama.DescribeAclsResponse{Version: 1, ResourceAcls: []*sarama.ResourceAcls{{
		Resource: sarama.Resource{ResourceType: sarama.AclResourceTopic, ResourceName: "orders", ResourcePatternType: sarama.AclPatternLiteral},
		Acls:     []*sarama.Acl{{Principal: "User:Alice", Host: "*", Operation: sarama.AclOperationRead, PermissionType: sarama.AclPermissionAllow}},
	}}}
	unauthorized := &sarama.DescribeAclsResponse{Version: 1, Err: sarama.ErrClusterAuthorizationFailed}

	for _, tc := range []struct {
		name         string
		wantVisible  bool
		responses    []any
		wantErr      string
		wantRequests int
	}{
		{name: "create visible immediately", wantVisible: true, responses: []any{present}, wantRequests: 1},
		{name: "create retries until visible", wantVisible: true, responses: []any{missing, otherACL, present}, wantRequests: 3},
		{name: "create never visible", wantVisible: true, responses: []any{missing}, wantErr: "after 10 attempts", wantRequests: 10},
		{name: "delete gone immediately", wantVisible: false, responses: []any{missing}, wantRequests: 1},
		{name: "delete retries until gone", wantVisible: false, responses: []any{present, present, missing}, wantRequests: 3},
		{name: "delete ignores other ACL on resource", wantVisible: false, responses: []any{otherACL}, wantRequests: 1},
		{name: "broker error stops immediately", wantVisible: true, responses: []any{unauthorized, present}, wantErr: sarama.ErrClusterAuthorizationFailed.Error(), wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mock := newACLWaitTestClient(t, tc.responses...)

			err := waitForACL(context.Background(), client, acl, tc.wantVisible)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			reqs := describeRequests(mock)
			if len(reqs) != tc.wantRequests {
				t.Errorf("got %d DescribeAcls requests, want %d", len(reqs), tc.wantRequests)
			}
			for _, r := range reqs {
				if r.AclFilter.ResourceName == nil || r.AclFilter.Principal == nil || r.AclFilter.Host == nil {
					t.Errorf("broad DescribeAcls request sent: %+v", r.AclFilter)
				}
			}
		})
	}
}

func TestWaitForACLHonorsCancelledContext(t *testing.T) {
	acl := StringlyTypedACL{
		ACL:      ACL{Principal: "User:Alice", Host: "*", Operation: "Write", PermissionType: "Allow"},
		Resource: Resource{Type: "Topic", Name: "orders", PatternTypeFilter: "Literal"},
	}
	client, mock := newACLWaitTestClient(t, &sarama.DescribeAclsResponse{Version: 1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForACL(ctx, client, acl, true); err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if n := len(describeRequests(mock)); n != 0 {
		t.Errorf("got %d DescribeAcls requests after cancellation, want 0", n)
	}
}
