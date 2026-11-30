package slack

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/acctest"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserGroupDataSourceSelectors(t *testing.T) {
	tests := []struct {
		name  string
		query map[string]interface{}
		valid bool
	}{
		{"name", map[string]interface{}{"name": "Billing on-call"}, true},
		{"id", map[string]interface{}{"usergroup_id": "S1"}, true},
		{"handle", map[string]interface{}{"handle": "billing-oncall"}, true},
		{"mention", map[string]interface{}{"handle": "@billing-oncall"}, true},
		{"none", nil, false},
		{"name and id", map[string]interface{}{"name": "Billing on-call", "usergroup_id": "S1"}, false},
		{"name and handle", map[string]interface{}{"name": "Billing on-call", "handle": "billing-oncall"}, false},
		{"id and handle", map[string]interface{}{"usergroup_id": "S1", "handle": "billing-oncall"}, false},
		{"all", map[string]interface{}{"name": "Billing on-call", "usergroup_id": "S1", "handle": "billing-oncall"}, false},
		{"empty", map[string]interface{}{"handle": ""}, false},
		{"empty mention", map[string]interface{}{"handle": "@"}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			diagnostics := Provider().ValidateDataSource("slack_usergroup", terraform.NewResourceConfigRaw(test.query))
			require.Equal(t, test.valid, !diagnostics.HasError(), "%v", diagnostics)
		})
	}
}

func TestUserGroupDataSourceLookup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/usergroups.list", r.URL.Path)
		assert.NotEqual(t, trueString, r.FormValue("include_disabled"))
		assert.Equal(t, trueString, r.FormValue("include_users"))
		groups := []slack.UserGroup{{
			ID: "S1", Name: "Billing on-call", Handle: "billing-oncall", Description: "Billing team",
			Users: []string{"U1"}, Prefs: slack.UserGroupPrefs{Channels: []string{"C1"}},
		}}
		if r.FormValue("include_disabled") == trueString {
			groups = append(groups, slack.UserGroup{ID: "S2", Handle: "disabled", DateDelete: 1})
		}
		writeSlackTestResponse(t, w, map[string]interface{}{"ok": true, "usergroups": groups})
	}))
	defer server.Close()
	client := testUserGroupClient(t, server)
	for _, query := range []map[string]interface{}{
		{"name": "Billing on-call"}, {"usergroup_id": "S1"},
		{"handle": "billing-oncall"}, {"handle": "@billing-oncall"},
	} {
		d := schema.TestResourceDataRaw(t, dataSourceUserGroup().Schema, query)
		require.Empty(t, dataSourceUserGroupRead(context.Background(), d, client))
		require.Equal(t, "S1", d.Id())
		require.Equal(t, "S1", d.Get("usergroup_id"))
		require.Equal(t, "Billing on-call", d.Get("name"))
		require.Equal(t, "billing-oncall", d.Get("handle"))
		require.Equal(t, "Billing team", d.Get("description"))
		require.Equal(t, []interface{}{"U1"}, d.Get("users").(*schema.Set).List())
		require.Equal(t, []interface{}{"C1"}, d.Get("channels").(*schema.Set).List())
	}
	for _, handle := range []string{"missing", "disabled", "Billing-Oncall", "@@billing-oncall", "@"} {
		d := schema.TestResourceDataRaw(t, dataSourceUserGroup().Schema, map[string]interface{}{"handle": handle})
		require.True(t, dataSourceUserGroupRead(context.Background(), d, client).HasError(), handle)
	}
}

func TestUserGroupDataSourceAPIErrors(t *testing.T) {
	for _, apiError := range []string{"invalid_auth", "missing_scope", "internal_error"} {
		t.Run(apiError, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeSlackTestResponse(t, w, map[string]interface{}{"ok": false, "error": apiError})
			}))
			defer server.Close()
			d := schema.TestResourceDataRaw(t, dataSourceUserGroup().Schema, map[string]interface{}{"handle": "billing-oncall"})
			diagnostics := dataSourceUserGroupRead(context.Background(), d, testUserGroupClient(t, server))
			require.True(t, diagnostics.HasError())
			require.Contains(t, diagnostics[0].Summary, apiError)
		})
	}
}

func TestUserGroupDataSourceHandleCache(t *testing.T) {
	var requests int32
	groups := make([]slack.UserGroup, 100)
	for i := range groups {
		groups[i] = slack.UserGroup{ID: fmt.Sprintf("S%d", i), Handle: fmt.Sprintf("handle-%d", i)}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		assert.NotEqual(t, trueString, r.FormValue("include_disabled"))
		writeSlackTestResponse(t, w, map[string]interface{}{"ok": true, "usergroups": groups})
	}))
	defer server.Close()
	client := testUserGroupClient(t, server)
	var readers sync.WaitGroup
	for _, group := range groups {
		group := group
		d := schema.TestResourceDataRaw(t, dataSourceUserGroup().Schema, map[string]interface{}{"handle": "@" + group.Handle})
		readers.Add(1)
		go func() {
			defer readers.Done()
			if diagnostics := dataSourceUserGroupRead(context.Background(), d, client); diagnostics.HasError() {
				t.Error(diagnostics)
				return
			}
			if d.Id() != group.ID || d.Get("handle") != group.Handle {
				t.Errorf("unexpected result for %s: %s, %s", group.Handle, d.Id(), d.Get("handle"))
			}
		}()
	}
	readers.Wait()
	require.EqualValues(t, 1, atomic.LoadInt32(&requests))
}

// Exercise Terraform's actual refresh and plan behavior, including canonical
// handles differing from configuration and computed selectors in previous state.
func TestUserGroupDataSourceRefresh(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NotEqual(t, trueString, r.FormValue("include_disabled"))
		writeSlackTestResponse(t, w, map[string]interface{}{"ok": true, "usergroups": []slack.UserGroup{{
			ID: "S1", Name: "Billing on-call", Handle: "billing-oncall",
		}}})
	}))
	defer server.Close()
	factories := func(legacy *int32) map[string]func() (*schema.Provider, error) {
		return map[string]func() (*schema.Provider, error){"slack": func() (*schema.Provider, error) {
			p := Provider()
			if atomic.LoadInt32(legacy) != 0 {
				// The v1.3.2 schema: only name/ID inputs, with a computed handle.
				s := p.DataSourcesMap["slack_usergroup"].Schema
				s["name"].ExactlyOneOf = []string{"name", "usergroup_id"}
				s["usergroup_id"].ExactlyOneOf = []string{"name", "usergroup_id"}
				s["handle"] = &schema.Schema{Type: schema.TypeString, Computed: true}
			}
			p.ConfigureContextFunc = func(context.Context, *schema.ResourceData) (interface{}, diag.Diagnostics) {
				return testUserGroupClient(t, server), nil
			}
			return p, nil
		}}
	}
	check := resource.ComposeTestCheckFunc(
		resource.TestCheckResourceAttr("data.slack_usergroup.test", "id", "S1"),
		resource.TestCheckResourceAttr("data.slack_usergroup.test", "usergroup_id", "S1"),
		resource.TestCheckResourceAttr("data.slack_usergroup.test", "name", "Billing on-call"),
		resource.TestCheckResourceAttr("data.slack_usergroup.test", "handle", "billing-oncall"),
	)
	for _, selector := range []string{`name = "Billing on-call"`, `usergroup_id = "S1"`, `handle = "billing-oncall"`, `handle = "@billing-oncall"`} {
		t.Run(selector, func(t *testing.T) {
			config := fmt.Sprintf("provider \"slack\" { token = \"test-token\" }\ndata \"slack_usergroup\" \"test\" { %s }\noutput \"group_id\" { value = data.slack_usergroup.test.id }", selector)
			var legacy int32
			if selector == `name = "Billing on-call"` || selector == `usergroup_id = "S1"` {
				legacy = 1
			}
			resource.UnitTest(t, resource.TestCase{
				ProviderFactories: factories(&legacy),
				Steps: []resource.TestStep{
					{Config: config, Check: check},
					{PreConfig: func() { atomic.StoreInt32(&legacy, 0) }, RefreshState: true, Check: check},
					{Config: config, PlanOnly: true, Check: check},
				},
			})
		})
	}
}

func TestAccSlackUserGroupDataSource_basic(t *testing.T) {
	testAccPreCheck(t)

	resourceName := "slack_usergroup.test"
	dataSourceName := "data.slack_usergroup.test"

	var providers []*schema.Provider
	t.Run("search non-existent by ID", func(t *testing.T) {
		resource.ParallelTest(t, resource.TestCase{
			PreCheck:          func() { testAccPreCheck(t) },
			ProviderFactories: testAccProviderFactories(&providers),
			Steps: []resource.TestStep{
				{
					Config:      testAccCheckSlackUserGroupDataSourceConfigNonExistentID,
					ExpectError: regexp.MustCompile(`could not find usergroup`),
				},
			},
		})
	})

	t.Run("search non-existent by name", func(t *testing.T) {
		resource.ParallelTest(t, resource.TestCase{
			PreCheck:          func() { testAccPreCheck(t) },
			ProviderFactories: testAccProviderFactories(&providers),
			Steps: []resource.TestStep{
				{
					Config:      testAccCheckSlackUserGroupDataSourceConfigNonExistentName,
					ExpectError: regexp.MustCompile(`could not find usergroup`),
				},
			},
		})
	})

	t.Run("search without setting any field", func(t *testing.T) {
		resource.ParallelTest(t, resource.TestCase{
			PreCheck:          func() { testAccPreCheck(t) },
			ProviderFactories: testAccProviderFactories(&providers),
			Steps: []resource.TestStep{
				{
					Config:      testAccCheckSlackUserGroupDataSourceConfigMissingFields,
					ExpectError: regexp.MustCompile(`Invalid combination of arguments`),
				},
			},
		})
	})

	t.Run("search by name and ID", func(t *testing.T) {
		name := acctest.RandomWithPrefix(userGroupResourceNamePrefix)
		users := []string{testUser00.id, testUser01.id}
		channel := createTestConversation(t)
		createUserGroup := testAccSlackUserGroupWithUsers(name, []string{channel.ID}, users)
		resource.ParallelTest(t, resource.TestCase{
			PreCheck:          func() { testAccPreCheck(t) },
			ProviderFactories: testAccProviderFactories(&providers),
			Steps: []resource.TestStep{
				{
					Config:      testAccCheckSlackUserGroupDataSourceConfigByNameAndID(createUserGroup),
					ExpectError: regexp.MustCompile(`Invalid combination of arguments`),
				},
			},
		})
	})

	t.Run("search by ID", func(t *testing.T) {
		name := acctest.RandomWithPrefix(userGroupResourceNamePrefix)
		users := []string{testUser00.id, testUser01.id}
		channel := createTestConversation(t)
		createUserGroup := testAccSlackUserGroupWithUsers(name, []string{channel.ID}, users)
		resource.ParallelTest(t, resource.TestCase{
			PreCheck:          func() { testAccPreCheck(t) },
			ProviderFactories: testAccProviderFactories(&providers),
			Steps: []resource.TestStep{
				{
					Config: testAccCheckSlackUserGroupDataSourceConfigByID(createUserGroup),
					Check: resource.ComposeTestCheckFunc(
						testAccCheckSlackUserGroupDataSourceID(dataSourceName),
						resource.TestCheckResourceAttrPair(dataSourceName, "usergroup_id", resourceName, "id"),
						resource.TestCheckResourceAttrPair(dataSourceName, "name", resourceName, "name"),
						resource.TestCheckResourceAttrPair(dataSourceName, "description", resourceName, "description"),
						resource.TestCheckResourceAttrPair(dataSourceName, "handle", resourceName, "handle"),
						resource.TestCheckResourceAttrPair(dataSourceName, "users", resourceName, "users"),
						resource.TestCheckResourceAttrPair(dataSourceName, "channels", resourceName, "channels"),
					),
				},
			},
		})
	})

	t.Run("search by name", func(t *testing.T) {
		name := acctest.RandomWithPrefix(userGroupResourceNamePrefix)
		users := []string{testUser00.id, testUser01.id}
		channel := createTestConversation(t)
		createUserGroup := testAccSlackUserGroupWithUsers(name, []string{channel.ID}, users)
		resource.ParallelTest(t, resource.TestCase{
			PreCheck:          func() { testAccPreCheck(t) },
			ProviderFactories: testAccProviderFactories(&providers),
			Steps: []resource.TestStep{
				{
					Config: testAccCheckSlackUserGroupDataSourceConfigByName(createUserGroup),
					Check: resource.ComposeTestCheckFunc(
						testAccCheckSlackUserGroupDataSourceID(dataSourceName),
						resource.TestCheckResourceAttrPair(dataSourceName, "usergroup_id", resourceName, "id"),
						resource.TestCheckResourceAttrPair(dataSourceName, "name", resourceName, "name"),
						resource.TestCheckResourceAttrPair(dataSourceName, "description", resourceName, "description"),
						resource.TestCheckResourceAttrPair(dataSourceName, "handle", resourceName, "handle"),
						resource.TestCheckResourceAttrPair(dataSourceName, "users", resourceName, "users"),
						resource.TestCheckResourceAttrPair(dataSourceName, "channels", resourceName, "channels"),
					),
				},
			},
		})
	})
}

func testAccCheckSlackUserGroupDataSourceID(n string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[n]
		if !ok {
			return fmt.Errorf("can't find slack usergroup data source: %s", n)
		}

		if rs.Primary.ID == "" {
			return fmt.Errorf("slack usergroup data source id not set")
		}
		return nil
	}
}

const (
	testAccCheckSlackUserGroupDataSourceConfigNonExistentID = `
data slack_usergroup test {
 usergroup_id = "non-existent"
}
`
	testAccCheckSlackUserGroupDataSourceConfigNonExistentName = `
data slack_usergroup test {
 name = "non-existent"
}
`

	testAccCheckSlackUserGroupDataSourceConfigMissingFields = `
data slack_usergroup test {
}
`
	testAccCheckSlackUserGroupDataSourceConfigExistentIDAndName = `
data slack_usergroup test {
  usergroup_id = slack_usergroup.test.id
  name = slack_usergroup.test.name
}
`

	testAccCheckSlackUserGroupDataSourceConfigExistentID = `
data slack_usergroup test {
  usergroup_id = slack_usergroup.test.id
}
`

	testAccCheckSlackUserGroupDataSourceConfigExistentName = `
data slack_usergroup test {
  name = slack_usergroup.test.name
}
`
)

func testAccCheckSlackUserGroupDataSourceConfigByID(group slack.UserGroup) string {
	return testAccSlackUserGroupConfig(group) + testAccCheckSlackUserGroupDataSourceConfigExistentID
}

func testAccCheckSlackUserGroupDataSourceConfigByName(group slack.UserGroup) string {
	return testAccSlackUserGroupConfig(group) + testAccCheckSlackUserGroupDataSourceConfigExistentName
}

func testAccCheckSlackUserGroupDataSourceConfigByNameAndID(group slack.UserGroup) string {
	return testAccSlackUserGroupConfig(group) + testAccCheckSlackUserGroupDataSourceConfigExistentIDAndName
}
