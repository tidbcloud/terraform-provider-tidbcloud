package provider

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	mockClient "github.com/tidbcloud/terraform-provider-tidbcloud/mock"
	"github.com/tidbcloud/terraform-provider-tidbcloud/tidbcloud"
)

func TestAccMemberResource(t *testing.T) {
	memberResourceName := "tidbcloud_member.test"
	// Use a unique email so repeated runs do not collide with stale invites.
	email := fmt.Sprintf("tf-acc-%s@example.com", GenerateRandomString(8))
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Create and Read testing
			{
				Config: testAccMemberResourceConfig(email, "org:member"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(memberResourceName, "email", email),
					resource.TestCheckResourceAttr(memberResourceName, "org_role", "org:member"),
					resource.TestCheckResourceAttrSet(memberResourceName, "user_id"),
					resource.TestCheckResourceAttrSet(memberResourceName, "status"),
				),
			},
			// Update testing
			{
				Config: testAccMemberResourceConfig(email, "org:billing_viewer"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(memberResourceName, "org_role", "org:billing_viewer"),
				),
			},
			// Import testing (by email)
			{
				ResourceName:                         memberResourceName,
				ImportState:                          true,
				ImportStateId:                        email,
				ImportStateVerify:                    true,
				ImportStateVerifyIdentifierAttribute: "email",
			},
		},
	})
}

// memberStore is a minimal stateful fake of the member API used by the unit
// tests so that List/Invite/Update/Delete behave consistently across the many
// reads the testing framework performs.
type memberStore struct {
	email   string
	userId  string
	orgRole string
	status  string
	deleted bool
	// failList makes ListMembers return an error, to exercise the
	// create-succeeded-but-read-failed path.
	failList    bool
	deleteCalls int
	// unfilteredLists counts ListMembers calls without an email filter, which
	// only memberListCache makes.
	unfilteredLists int
}

func (m *memberStore) toUser() tidbcloud.OpenApiUser {
	email, userId, orgRole, status := m.email, m.userId, m.orgRole, m.status
	return tidbcloud.OpenApiUser{
		Email:   &email,
		UserId:  &userId,
		Status:  &status,
		OrgRole: &tidbcloud.OpenApiRbacRole{RbacRole: orgRole},
	}
}

func newMemberMock(t *testing.T) (*mockClient.MockTiDBCloudIAMClient, *memberStore) {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	s := mockClient.NewMockTiDBCloudIAMClient(ctrl)
	store := &memberStore{
		email:   "tf-test@example.com",
		userId:  "user-123",
		orgRole: "org:member",
		status:  "Pending",
	}

	s.EXPECT().InviteMembers(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, body *tidbcloud.OpenApiInviteUsersReq) (*tidbcloud.OpenApiInviteUsersRsp, error) {
			store.deleted = false
			if body.OrgRole != nil {
				store.orgRole = body.OrgRole.RbacRole
			}
			return &tidbcloud.OpenApiInviteUsersRsp{
				Success: Ptr(true),
				Users:   []tidbcloud.OpenApiInviteUserResult{{Email: &store.email, UserId: &store.userId}},
			}, nil
		}).AnyTimes()

	s.EXPECT().ListMembers(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, p *tidbcloud.ListMembersParams) (*tidbcloud.OpenApiListUsersRsp, error) {
			if store.failList {
				return nil, errors.New("transient list error")
			}
			if p == nil || p.Email == nil {
				store.unfilteredLists++
			}
			if store.deleted {
				return &tidbcloud.OpenApiListUsersRsp{}, nil
			}
			return &tidbcloud.OpenApiListUsersRsp{Users: []tidbcloud.OpenApiUser{store.toUser()}}, nil
		}).AnyTimes()

	s.EXPECT().UpdateMember(gomock.Any(), store.userId, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, body *tidbcloud.OpenApiUpdateUserReq) error {
			if body.OrgRole != nil {
				store.orgRole = body.OrgRole.RbacRole
			}
			return nil
		}).AnyTimes()

	s.EXPECT().DeleteMember(gomock.Any(), store.userId).DoAndReturn(
		func(_ context.Context, _ string) error {
			store.deleted = true
			store.deleteCalls++
			return nil
		}).AnyTimes()

	return s, store
}

func TestUTMemberResource(t *testing.T) {
	setupTestEnv()

	s, store := newMemberMock(t)
	defer HookGlobal(&NewIAMClient, func(publicKey string, privateKey string, iamEndpoint string, userAgent string) (tidbcloud.TiDBCloudIAMClient, error) {
		return s, nil
	})()

	memberResourceName := "tidbcloud_member.test"
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Create and Read
			{
				Config: testUTMemberResourceConfig(store.email, "org:member"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(memberResourceName, "email", store.email),
					resource.TestCheckResourceAttr(memberResourceName, "org_role", "org:member"),
					resource.TestCheckResourceAttr(memberResourceName, "user_id", store.userId),
					resource.TestCheckResourceAttr(memberResourceName, "status", "Pending"),
				),
			},
			// Update org role in place
			{
				Config: testUTMemberResourceConfig(store.email, "org:owner"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(memberResourceName, "org_role", "org:owner"),
				),
			},
			// Delete is performed automatically by the test framework.
		},
	})
	// Only Read lists the members without an email filter; the reads right
	// after create and update filter by email.
	if store.unfilteredLists == 0 {
		t.Error("Read did not look the member up through memberListCache")
	}
}

// TestUTMemberResourceCreateKeepsStateOnReadFailure reproduces the
// invite-succeeded-but-read-failed create: the apply must fail AND the
// invited member must be persisted to state, so the next apply replaces the
// tracked (tainted) member instead of leaving an unmanaged invitation behind
// and inviting a second one.
func TestUTMemberResourceCreateKeepsStateOnReadFailure(t *testing.T) {
	setupTestEnv()

	s, store := newMemberMock(t)
	defer HookGlobal(&NewIAMClient, func(publicKey string, privateKey string, iamEndpoint string, userAgent string) (tidbcloud.TiDBCloudIAMClient, error) {
		return s, nil
	})()

	memberResourceName := "tidbcloud_member.test"
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// InviteMembers succeeds, the follow-up ListMembers fails: the
			// step errors, but the member is now tracked in (tainted) state.
			{
				PreConfig:   func() { store.failList = true },
				Config:      testUTMemberResourceConfig(store.email, "org:member"),
				ExpectError: regexp.MustCompile("Unable to read invited member"),
			},
			// With reads working again, the tainted member is replaced: the
			// tracked invitation is deleted first, then re-invited cleanly.
			{
				PreConfig: func() { store.failList = false },
				Config:    testUTMemberResourceConfig(store.email, "org:member"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(memberResourceName, "user_id", store.userId),
					resource.TestCheckResourceAttr(memberResourceName, "status", "Pending"),
				),
			},
		},
	})
	// Two deletes prove step 1 persisted state: one for the tainted replace,
	// one for the framework's final destroy. Without the persisted state the
	// first invitation is never tracked, so only the final destroy deletes.
	if store.deleteCalls != 2 {
		t.Fatalf("expected 2 DeleteMember calls (tainted replace + destroy), got %d", store.deleteCalls)
	}
}

// TestUTMemberResourceEmptyRoles applies a config with `project_roles = []`
// and `instance_roles = []`. The plan after the apply must be empty: Read has
// to keep the empty sets instead of storing null, which would show a
// `null -> []` diff on every plan.
func TestUTMemberResourceEmptyRoles(t *testing.T) {
	setupTestEnv()

	s, store := newMemberMock(t)
	defer HookGlobal(&NewIAMClient, func(publicKey string, privateKey string, iamEndpoint string, userAgent string) (tidbcloud.TiDBCloudIAMClient, error) {
		return s, nil
	})()

	memberResourceName := "tidbcloud_member.test"
	resource.Test(t, resource.TestCase{
		IsUnitTest:               true,
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testUTMemberResourceEmptyRolesConfig(store.email, "org:member"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(memberResourceName, "project_roles.#", "0"),
					resource.TestCheckResourceAttr(memberResourceName, "instance_roles.#", "0"),
				),
			},
			// A refresh of the applied state must not produce a diff either.
			{
				Config:   testUTMemberResourceEmptyRolesConfig(store.email, "org:member"),
				PlanOnly: true,
			},
		},
	})
}

// TestMemberResourceReadRoles calls Read with a prior state and an API member,
// and checks what Read stores for one role attribute. It runs every case for
// project_roles and for instance_roles; the other attribute is unset in the
// prior state and absent from the API, so it must stay null.
func TestMemberResourceReadRoles(t *testing.T) {
	scopeId := "scope-1"
	stateRoles := func(rbacRole string) []memberRoleModel {
		return []memberRoleModel{{RbacRole: types.StringValue(rbacRole), ScopeId: types.StringValue(scopeId)}}
	}
	apiRoles := func(rbacRole string) []tidbcloud.OpenApiRbacRole {
		return []tidbcloud.OpenApiRbacRole{{RbacRole: rbacRole, ScopeId: &scopeId}}
	}

	for _, attr := range []struct {
		name     string
		rbacRole string
		setPrior func(data *memberResourceData, roles []memberRoleModel)
		setAPI   func(member *tidbcloud.OpenApiUser, roles []tidbcloud.OpenApiRbacRole)
		other    string
	}{
		{
			name:     "project_roles",
			rbacRole: "project:dev",
			setPrior: func(data *memberResourceData, roles []memberRoleModel) { data.ProjectRoles = roles },
			setAPI:   func(member *tidbcloud.OpenApiUser, roles []tidbcloud.OpenApiRbacRole) { member.ProjectRoles = roles },
			other:    "instance_roles",
		},
		{
			name:     "instance_roles",
			rbacRole: "cluster:viewer",
			setPrior: func(data *memberResourceData, roles []memberRoleModel) { data.InstanceRoles = roles },
			setAPI:   func(member *tidbcloud.OpenApiUser, roles []tidbcloud.OpenApiRbacRole) { member.InstanceRoles = roles },
			other:    "project_roles",
		},
	} {
		for _, tc := range []struct {
			name  string
			prior []memberRoleModel
			api   []tidbcloud.OpenApiRbacRole
			// wantNull is whether the attribute must be null after Read;
			// otherwise it must be a set with wantRoles as its elements.
			wantNull  bool
			wantRoles []memberRoleModel
		}{
			{name: "empty set in state, no roles in API", prior: []memberRoleModel{}, api: nil, wantRoles: []memberRoleModel{}},
			{name: "empty set in state, empty role list in API", prior: []memberRoleModel{}, api: []tidbcloud.OpenApiRbacRole{}, wantRoles: []memberRoleModel{}},
			{name: "unset in state, no roles in API", prior: nil, api: nil, wantNull: true},
			{name: "unset in state, empty role list in API", prior: nil, api: []tidbcloud.OpenApiRbacRole{}, wantNull: true},
			{name: "unset in state, roles in API", prior: nil, api: apiRoles(attr.rbacRole), wantRoles: stateRoles(attr.rbacRole)},
			{name: "empty set in state, roles in API", prior: []memberRoleModel{}, api: apiRoles(attr.rbacRole), wantRoles: stateRoles(attr.rbacRole)},
			{name: "roles in state, no roles in API", prior: stateRoles(attr.rbacRole), api: nil, wantRoles: []memberRoleModel{}},
		} {
			t.Run(attr.name+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				email, userId := "tf-test@example.com", "user-123"
				member := tidbcloud.OpenApiUser{
					Email:   &email,
					UserId:  &userId,
					OrgRole: &tidbcloud.OpenApiRbacRole{RbacRole: "org:member"},
				}
				attr.setAPI(&member, tc.api)

				client := mockClient.NewMockTiDBCloudIAMClient(gomock.NewController(t))
				client.EXPECT().ListMembers(gomock.Any(), gomock.Any()).Return(
					&tidbcloud.OpenApiListUsersRsp{Users: []tidbcloud.OpenApiUser{member}}, nil)
				r := memberResource{provider: &tidbcloudProvider{configured: true, IAMClient: client, memberCache: &memberListCache{}}}

				prior := memberResourceData{
					Email:   types.StringValue(email),
					OrgRole: types.StringValue("org:member"),
					UserId:  types.StringValue(userId),
				}
				attr.setPrior(&prior, tc.prior)
				state := rootPasswordState(t, &r, &prior)

				resp := fwresource.ReadResponse{State: state}
				r.Read(ctx, fwresource.ReadRequest{State: state}, &resp)
				if resp.Diagnostics.HasError() {
					t.Fatalf("Read failed: %v", resp.Diagnostics)
				}

				var got types.Set
				if diags := resp.State.GetAttribute(ctx, path.Root(attr.name), &got); diags.HasError() {
					t.Fatal(diags)
				}
				if got.IsNull() != tc.wantNull {
					t.Fatalf("%s is %s after Read, want null = %t", attr.name, got, tc.wantNull)
				}
				if !tc.wantNull {
					gotRoles := []memberRoleModel{}
					if diags := got.ElementsAs(ctx, &gotRoles, false); diags.HasError() {
						t.Fatal(diags)
					}
					if !reflect.DeepEqual(gotRoles, tc.wantRoles) {
						t.Fatalf("%s is %v after Read, want %v", attr.name, gotRoles, tc.wantRoles)
					}
				}

				var other types.Set
				if diags := resp.State.GetAttribute(ctx, path.Root(attr.other), &other); diags.HasError() {
					t.Fatal(diags)
				}
				if !other.IsNull() {
					t.Fatalf("%s is %s after Read, want null", attr.other, other)
				}
			})
		}
	}
}

func testUTMemberResourceEmptyRolesConfig(email, orgRole string) string {
	return fmt.Sprintf(`
resource "tidbcloud_member" "test" {
	email          = "%s"
	org_role       = "%s"
	project_roles  = []
	instance_roles = []
}
`, email, orgRole)
}

func testAccMemberResourceConfig(email, orgRole string) string {
	return fmt.Sprintf(`
resource "tidbcloud_member" "test" {
	email    = "%s"
	org_role = "%s"
}
`, email, orgRole)
}

func testUTMemberResourceConfig(email, orgRole string) string {
	return fmt.Sprintf(`
resource "tidbcloud_member" "test" {
	email    = "%s"
	org_role = "%s"
}
`, email, orgRole)
}
