package slack

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/slack-go/slack"
)

func dataSourceUserGroup() *schema.Resource {
	return &schema.Resource{
		ReadContext: dataSourceUserGroupRead,

		Schema: map[string]*schema.Schema{
			"usergroup_id": {
				Type:         schema.TypeString,
				Optional:     true,
				ExactlyOneOf: []string{"name", "usergroup_id", "handle"},
			},
			"name": {
				Type:         schema.TypeString,
				Optional:     true,
				ExactlyOneOf: []string{"name", "usergroup_id", "handle"},
			},
			"channels": {
				Type: schema.TypeSet,
				Elem: &schema.Schema{
					Type: schema.TypeString,
				},
				Set:      schema.HashString,
				Computed: true,
			},
			"description": {
				Type:     schema.TypeString,
				Computed: true,
			},
			"handle": {
				Type:         schema.TypeString,
				Optional:     true,
				Computed:     true,
				ExactlyOneOf: []string{"name", "usergroup_id", "handle"},
				ValidateFunc: func(v interface{}, k string) ([]string, []error) {
					if strings.TrimPrefix(v.(string), "@") == "" {
						return nil, []error{fmt.Errorf("%s must not be empty after removing one leading @", k)}
					}
					return nil, nil
				},
			},
			"users": {
				Type: schema.TypeSet,
				Elem: &schema.Schema{
					Type: schema.TypeString,
				},
				Set:      schema.HashString,
				Computed: true,
			},
		},
	}
}

func dataSourceUserGroupRead(ctx context.Context, d *schema.ResourceData, m interface{}) diag.Diagnostics {
	var (
		group slack.UserGroup
		err   error
	)

	// Select before populating state: all selectors are also returned as attributes.
	if name, ok := d.GetOk("name"); ok {
		group, err = findUserGroupByName(ctx, d, m, name.(string), false)
	} else if id, ok := d.GetOk("usergroup_id"); ok {
		group, err = findUserGroupByID(ctx, d, m, id.(string), false)
	} else if handle, ok := d.GetOk("handle"); ok {
		bareHandle := strings.TrimPrefix(handle.(string), "@")
		if bareHandle == "" {
			return diag.Errorf("handle must not be empty after removing one leading @")
		}
		group, err = findUserGroupByHandle(ctx, d, m, bareHandle, false)
	} else {
		return diag.Errorf("your query returned no results. Please change your search criteria and try again")
	}
	if err != nil {
		return diag.FromErr(err)
	}

	d.SetId(group.ID)
	if err := d.Set("usergroup_id", group.ID); err != nil {
		return diag.FromErr(fmt.Errorf("error setting usergroup ID: %s", err))
	}
	return updateUserGroupData(d, group)
}
