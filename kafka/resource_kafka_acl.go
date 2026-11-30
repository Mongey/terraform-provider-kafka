package kafka

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
)

func kafkaACLResource() *schema.Resource {
	//lintignore:R011
	return &schema.Resource{
		CreateContext: aclCreate,
		ReadContext:   aclRead,
		DeleteContext: aclDelete,
		Importer: &schema.ResourceImporter{
			StateContext: importACL,
		},
		SchemaVersion: 1,
		MigrateState:  migrateKafkaAclState, //nolint:staticcheck // Preserve migration support for existing ACL state.
		Schema: map[string]*schema.Schema{
			"resource_name": {
				Type:        schema.TypeString,
				Required:    true,
				ForceNew:    true,
				Description: "The name of the resource",
			},
			"resource_type": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"resource_pattern_type_filter": {
				Type:             schema.TypeString,
				Default:          "Literal",
				Optional:         true,
				ForceNew:         true,
				ValidateDiagFunc: validateDiagFunc(validation.StringInSlice([]string{"Literal", "Prefixed"}, false)),
				Description:      "How to match the resource name. Valid values: Literal (exact match) or Prefixed (match resources with the given prefix).",
			},
			"acl_principal": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"acl_host": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"acl_operation": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"acl_permission_type": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
		},
	}
}

func aclCreate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	c := meta.(*LazyClient)
	a := aclInfo(d)

	log.Printf("[INFO] Creating ACL %s", a)
	err := c.CreateACL(a)

	if err != nil {
		log.Println("[ERROR] Failed to create ACL")
		return diag.FromErr(err)
	}

	d.SetId(a.String())

	// Wait for ACL to be visible in Kafka before returning
	// This handles eventual consistency and ensures the ACL is actually created
	log.Printf("[INFO] Waiting for ACL %s to be visible in Kafka", a)
	err = waitForACLToBeVisible(ctx, c, a)
	if err != nil {
		log.Printf("[ERROR] ACL created but not visible: %v", err)
		return diag.FromErr(err)
	}

	return nil
}

func aclDelete(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	c := meta.(*LazyClient)
	a := aclInfo(d)
	log.Printf("[INFO] Deleting ACL %s", a)

	err := c.DeleteACL(a)
	if err != nil {
		return diag.FromErr(err)
	}

	// Wait for ACL to be removed from Kafka before returning
	// This handles eventual consistency and ensures the ACL is actually deleted
	log.Printf("[INFO] Waiting for ACL %s to be removed from Kafka", a)
	err = waitForACLToBeDeleted(ctx, c, a)
	if err != nil {
		log.Printf("[ERROR] ACL deletion requested but still visible: %v", err)
		return diag.FromErr(err)
	}

	return nil
}

func aclRead(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	log.Println("[INFO] Reading ACL")
	c := meta.(*LazyClient)
	a := aclInfo(d)
	log.Printf("[INFO] Reading ACL %s", a)

	currentACLs, err := c.ListACLs()
	if err != nil {
		return diag.FromErr(err)
	}

	for _, foundACLs := range currentACLs {
		// find only ACLs where ResourceName matches
		if foundACLs.ResourceName != a.Name {
			continue
		}
		if len(foundACLs.Acls) < 1 {
			continue
		}
		log.Printf("[INFO] Found (%d) ACL(s) for Resource %s: %+v.", len(foundACLs.Acls), foundACLs.ResourceName, foundACLs)

		for _, acl := range foundACLs.Acls {
			aclID := StringlyTypedACL{
				ACL: ACL{
					Principal:      acl.Principal,
					Host:           acl.Host,
					Operation:      ACLOperationToString(acl.Operation),
					PermissionType: ACLPermissionTypeToString(acl.PermissionType),
				},
				Resource: Resource{
					Type:              ACLResourceToString(foundACLs.ResourceType),
					Name:              foundACLs.ResourceName,
					PatternTypeFilter: foundACLs.ResourcePatternType.String(),
				},
			}

			// Found the ACL, so no need to remove it from state
			if a.String() == aclID.String() {
				return nil
			}
		}
	}

	// If we get here, the ACL was not found
	log.Printf("[INFO] Did not find ACL %s", a.String())
	d.SetId("")

	return nil
}

func importACL(ctx context.Context, d *schema.ResourceData, m interface{}) ([]*schema.ResourceData, error) {
	parts := strings.Split(d.Id(), "|")
	if len(parts) == 7 {
		errSet := errSetter{d: d}
		errSet.Set("acl_principal", parts[0])
		errSet.Set("acl_host", parts[1])
		errSet.Set("acl_operation", parts[2])
		errSet.Set("acl_permission_type", parts[3])
		errSet.Set("resource_type", parts[4])
		errSet.Set("resource_name", parts[5])
		errSet.Set("resource_pattern_type_filter", parts[6])
		if errSet.err != nil {
			return nil, errSet.err
		}
	} else {
		return nil, fmt.Errorf("failed importing resource; expected format is acl_principal|acl_host|acl_operation|acl_permission_type|resource_type|resource_name|resource_pattern_type_filter - got %v segments instead of 7", len(parts))
	}

	return []*schema.ResourceData{d}, nil
}

type errSetter struct {
	err error
	d   *schema.ResourceData
}

func (es *errSetter) Set(key string, value interface{}) {
	if es.err != nil {
		return
	}
	//lintignore:R001
	es.err = es.d.Set(key, value)
}

func aclInfo(d *schema.ResourceData) StringlyTypedACL {
	s := StringlyTypedACL{
		ACL: ACL{
			Principal:      d.Get("acl_principal").(string),
			Host:           d.Get("acl_host").(string),
			Operation:      d.Get("acl_operation").(string),
			PermissionType: d.Get("acl_permission_type").(string),
		},
		Resource: Resource{
			Type:              d.Get("resource_type").(string),
			Name:              d.Get("resource_name").(string),
			PatternTypeFilter: d.Get("resource_pattern_type_filter").(string),
		},
	}
	return s
}

// aclIsVisible asks Kafka for exactly this ACL with one filtered DescribeAcls
// request, instead of invalidating the cache and listing every ACL on the cluster.
func aclIsVisible(c *LazyClient, expectedACL StringlyTypedACL) (bool, error) {
	resources, err := c.DescribeACLs(expectedACL)
	if err != nil {
		return false, err
	}

	for _, foundACLs := range resources {
		for _, acl := range foundACLs.Acls {
			foundACL := StringlyTypedACL{
				ACL: ACL{
					Principal:      acl.Principal,
					Host:           acl.Host,
					Operation:      ACLOperationToString(acl.Operation),
					PermissionType: ACLPermissionTypeToString(acl.PermissionType),
				},
				Resource: Resource{
					Type:              ACLResourceToString(foundACLs.ResourceType),
					Name:              foundACLs.ResourceName,
					PatternTypeFilter: foundACLs.ResourcePatternType.String(),
				},
			}
			if expectedACL.String() == foundACL.String() {
				return true, nil
			}
		}
	}
	return false, nil
}

// waitForACL polls until the ACL's visibility matches wantVisible.
// This handles eventual consistency issues with Kafka ACL propagation.
func waitForACL(ctx context.Context, c *LazyClient, a StringlyTypedACL, wantVisible bool) error {
	maxRetries := 10
	retryInterval := 200 * time.Millisecond

	for i := 0; i < maxRetries; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		visible, err := aclIsVisible(c, a)
		if err != nil {
			return fmt.Errorf("failed to describe ACL: %w", err)
		}
		if visible == wantVisible {
			// A list refill may have observed older state while this ACL propagated.
			if err := c.InvalidateACLCache(); err != nil {
				return fmt.Errorf("failed to invalidate ACL cache: %w", err)
			}
			log.Printf("[INFO] ACL %s visible=%t in Kafka (attempt %d)", a, visible, i+1)
			return nil
		}

		if i < maxRetries-1 {
			log.Printf("[DEBUG] ACL %s visible=%t, want %t, retrying in %v (attempt %d/%d)", a, visible, wantVisible, retryInterval, i+1, maxRetries)
			time.Sleep(retryInterval)
		}
	}

	return fmt.Errorf("ACL %s visible=%t after %d attempts over %v, want %t", a, !wantVisible, maxRetries, time.Duration(maxRetries)*retryInterval, wantVisible)
}

// waitForACLToBeVisible waits for an ACL to be visible in Kafka after creation
func waitForACLToBeVisible(ctx context.Context, c *LazyClient, expectedACL StringlyTypedACL) error {
	return waitForACL(ctx, c, expectedACL, true)
}

// waitForACLToBeDeleted waits for an ACL to be removed from Kafka after deletion
func waitForACLToBeDeleted(ctx context.Context, c *LazyClient, deletedACL StringlyTypedACL) error {
	return waitForACL(ctx, c, deletedACL, false)
}
