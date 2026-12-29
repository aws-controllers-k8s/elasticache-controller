// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package replication_group

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/elasticache"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/elasticache/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"

	svcapitypes "github.com/aws-controllers-k8s/elasticache-controller/apis/v1alpha1"
)

// memberLockedSpecPaths are the fields nothing can change while the group is a
// member: the GlobalReplicationGroup has no API for them. A change to one is
// sent, so AWS's rejection surfaces on the resource instead of the edit being
// silently ignored; an unchanged value is never sent.
var memberLockedSpecPaths = []string{
	"Spec.TransitEncryptionEnabled",
	"Spec.Durability",
}

func newMemberTestRG(grgID *string) *resource {
	ko := &svcapitypes.ReplicationGroup{}
	if grgID != nil {
		ko.Status.GlobalReplicationGroupInfo = &svcapitypes.GlobalReplicationGroupInfo{
			GlobalReplicationGroupID:         grgID,
			GlobalReplicationGroupMemberRole: aws.String("PRIMARY"),
		}
	}
	return &resource{ko: ko}
}

func TestIsGlobalDatastoreMember(t *testing.T) {
	cases := map[string]struct {
		id   *string
		want bool
	}{
		"no info":  {nil, false},
		"empty id": {aws.String(""), false},
		"member":   {aws.String("sgaui-grg"), true},
	}
	for name, tc := range cases {
		if got := isGlobalDatastoreMember(newMemberTestRG(tc.id)); got != tc.want {
			t.Errorf("%s: got %t, want %t", name, got, tc.want)
		}
	}
	// Status present with no ID at all.
	r := newMemberTestRG(nil)
	r.ko.Status.GlobalReplicationGroupInfo = &svcapitypes.GlobalReplicationGroupInfo{}
	if isGlobalDatastoreMember(r) {
		t.Error("info without an ID: got member")
	}
}

func TestStripDatastoreOwnedInput(t *testing.T) {
	newInput := func() *svcsdk.ModifyReplicationGroupInput {
		return &svcsdk.ModifyReplicationGroupInput{
			CacheNodeType:               aws.String("cache.r6g.large"),
			CacheParameterGroupName:     aws.String("default.redis7"),
			Engine:                      aws.String("redis"),
			EngineVersion:               aws.String("7.0"),
			AutomaticFailoverEnabled:    aws.Bool(true),
			AutoMinorVersionUpgrade:     aws.Bool(true),
			TransitEncryptionEnabled:    aws.Bool(true),
			TransitEncryptionMode:       svcsdktypes.TransitEncryptionModePreferred,
			Durability:                  svcsdktypes.DurabilityAsync,
			PrimaryClusterId:            aws.String("node-0001"),
			ReplicationGroupDescription: aws.String("kept"),
		}
	}

	in := newInput()
	stripDatastoreOwnedInput(in, newMemberTestRG(aws.String("sgaui-grg")), ackcompare.NewDelta())
	if in.CacheNodeType != nil || in.CacheParameterGroupName != nil || in.Engine != nil || in.EngineVersion != nil ||
		in.AutomaticFailoverEnabled != nil || in.AutoMinorVersionUpgrade != nil ||
		in.TransitEncryptionMode != "" || in.PrimaryClusterId != nil {
		t.Errorf("member input still carries datastore-owned fields: %+v", in)
	}
	if in.ReplicationGroupDescription == nil {
		t.Error("description was stripped")
	}

	in = newInput()
	stripDatastoreOwnedInput(in, newMemberTestRG(nil), ackcompare.NewDelta())
	if in.CacheNodeType == nil || in.AutoMinorVersionUpgrade == nil {
		t.Error("non-member input was modified")
	}
}

func TestSyncDatastoreMemberAdvisory(t *testing.T) {
	r := newMemberTestRG(aws.String("sgaui-grg"))
	other := "Other"
	ackcondition.SetAdvisory(r, corev1.ConditionTrue, nil, &other)

	syncDatastoreMemberAdvisory(r.ko)
	c := ackcondition.AdvisoryWithReason(r, datastoreMemberAdvisoryReason)
	if c == nil || c.Status != corev1.ConditionTrue || c.Message == nil {
		t.Fatalf("member advisory not set: %+v", c)
	}
	stamp := c.LastTransitionTime
	syncDatastoreMemberAdvisory(r.ko)
	if got := ackcondition.AdvisoryWithReason(r, datastoreMemberAdvisoryReason); got.LastTransitionTime != stamp {
		t.Error("unchanged advisory was re-stamped")
	}

	r.ko.Status.GlobalReplicationGroupInfo = nil
	syncDatastoreMemberAdvisory(r.ko)
	if ackcondition.AdvisoryWithReason(r, datastoreMemberAdvisoryReason) != nil {
		t.Error("advisory kept after leaving the datastore")
	}
	if len(ackcondition.AllOfType(r, ackv1alpha1.ConditionTypeAdvisory)) != 1 {
		t.Error("unrelated advisory was removed")
	}
}

// nodeGroups returns n observed node groups, as Describe reports after a reshard.
func nodeGroups(n int) []*svcapitypes.NodeGroup {
	ngs := make([]*svcapitypes.NodeGroup, 0, n)
	for i := 0; i < n; i++ {
		ngs = append(ngs, &svcapitypes.NodeGroup{})
	}
	return ngs
}

// memberDeltaFixtures returns a desired and latest pair in which every
// datastore-owned field differs, plus the description.
func memberDeltaFixtures(grgID *string) (*resource, *resource) {
	desired := newMemberTestRG(grgID)
	desired.ko.Spec.Description = aws.String("new")
	desired.ko.Spec.CacheNodeType = aws.String("cache.r6g.large")
	desired.ko.Spec.CacheParameterGroupName = aws.String("default.redis7")
	desired.ko.Spec.Engine = aws.String("redis")
	desired.ko.Spec.EngineVersion = aws.String("7.0")
	desired.ko.Spec.AutomaticFailoverEnabled = aws.Bool(false)
	desired.ko.Spec.AutoMinorVersionUpgrade = aws.Bool(false)
	desired.ko.Spec.TransitEncryptionEnabled = aws.Bool(false)
	desired.ko.Spec.Durability = aws.String("async")
	desired.ko.Spec.NumNodeGroups = aws.Int64(1)
	desired.ko.Spec.PrimaryClusterID = aws.String("node-0001")

	latest := newMemberTestRG(grgID)
	latest.ko.Spec.Description = aws.String("old")
	latest.ko.Spec.CacheNodeType = aws.String("cache.r6g.xlarge")
	latest.ko.Spec.CacheParameterGroupName = aws.String("global-datastore-redis7")
	latest.ko.Spec.Engine = aws.String("valkey")
	latest.ko.Spec.EngineVersion = aws.String("7.1")
	latest.ko.Spec.AutoMinorVersionUpgrade = aws.Bool(true)
	latest.ko.Spec.TransitEncryptionEnabled = aws.Bool(true)
	latest.ko.Spec.Durability = aws.String("disabled")
	latest.ko.Spec.NumNodeGroups = aws.Int64(2)
	latest.ko.Spec.PrimaryClusterID = aws.String("node-0001")
	latest.ko.Status.AutomaticFailover = aws.String("enabled")
	latest.ko.Status.NodeGroups = []*svcapitypes.NodeGroup{{
		NodeGroupMembers: []*svcapitypes.NodeGroupMember{
			{CacheClusterID: aws.String("node-0002"), CurrentRole: aws.String("primary")},
		},
	}}
	return desired, latest
}

func TestNewResourceDelta_MemberDropsDatastoreOwnedDifferences(t *testing.T) {
	desired, latest := memberDeltaFixtures(aws.String("sgaui-grg"))
	before := desired.ko.DeepCopy()

	delta := newResourceDelta(desired, latest)
	for _, p := range datastoreManagedSpecPaths {
		if delta.DifferentAt(p) {
			t.Errorf("%s still in delta", p)
		}
	}
	// Nothing can change these on a member, so the edit must reach AWS and its
	// rejection surface rather than be ignored.
	for _, p := range memberLockedSpecPaths {
		if !delta.DifferentAt(p) {
			t.Errorf("member-locked %s was dropped", p)
		}
	}
	if !delta.DifferentAt("Spec.Description") {
		t.Error("Spec.Description was dropped; only datastore-managed paths may be")
	}
	if !equality.Semantic.DeepEqual(before, desired.ko) {
		t.Error("desired was modified; declared values must stay in spec")
	}
}

func TestNewResourceDelta_NonMemberKeepsDifferences(t *testing.T) {
	desired, latest := memberDeltaFixtures(nil)
	delta := newResourceDelta(desired, latest)
	for _, p := range []string{"Spec.CacheNodeType", "Spec.AutomaticFailoverEnabled", "Spec.AutoMinorVersionUpgrade", "Spec.PrimaryClusterID"} {
		if !delta.DifferentAt(p) {
			t.Errorf("%s dropped for a non-member", p)
		}
	}
}

func TestDropDatastoreOwnedDifferences_NodeGroupConfiguration(t *testing.T) {
	cases := map[string]struct {
		declaredShards int
		wantDropped    bool
	}{
		"shard count differs": {declaredShards: 1, wantDropped: true},
		"replica-only change": {declaredShards: 2, wantDropped: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			desired := newMemberTestRG(aws.String("sgaui-grg"))
			for i := 0; i < tc.declaredShards; i++ {
				desired.ko.Spec.NodeGroupConfiguration = append(desired.ko.Spec.NodeGroupConfiguration,
					&svcapitypes.NodeGroupConfiguration{ReplicaCount: aws.Int64(2)})
			}
			latest := newMemberTestRG(aws.String("sgaui-grg"))
			latest.ko.Status.NodeGroups = nodeGroups(2)

			delta := ackcompare.NewDelta()
			delta.Add("Spec.NodeGroupConfiguration", desired.ko.Spec.NodeGroupConfiguration, nil)
			dropDatastoreOwnedDifferences(delta, desired, latest)
			if got := !delta.DifferentAt("Spec.NodeGroupConfiguration"); got != tc.wantDropped {
				t.Errorf("dropped = %v, want %v", got, tc.wantDropped)
			}
		})
	}
}

// availableRG returns a latest resource that passes CustomModifyReplicationGroup's
// availability checks, with n single-node shards.
func availableRG(grgID *string, n int) *resource {
	latest := newMemberTestRG(grgID)
	latest.ko.Status.Status = aws.String("available")
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("node-%d", i)
		latest.ko.Status.NodeGroups = append(latest.ko.Status.NodeGroups, &svcapitypes.NodeGroup{
			Status:           aws.String("available"),
			NodeGroupMembers: []*svcapitypes.NodeGroupMember{{CacheClusterID: aws.String(id)}},
		})
		latest.ko.Status.MemberClusters = append(latest.ko.Status.MemberClusters, aws.String(id))
	}
	return latest
}

func TestCustomModifyReplicationGroup_MemberStaleShardCount(t *testing.T) {
	// The datastore resharded the member to 3 shards; spec still declares 2 and
	// the last-requested annotation matches spec, which for a standalone group
	// reads as a rolled-back reshard.
	desired := newMemberTestRG(aws.String("sgaui-grg"))
	desired.ko.Spec.NumNodeGroups = aws.Int64(2)
	desired.ko.Spec.Description = aws.String("new")
	desired.ko.SetAnnotations(map[string]string{AnnotationLastRequestedNNG: "2"})
	latest := availableRG(aws.String("sgaui-grg"), 3)

	delta := ackcompare.NewDelta()
	delta.Add("Spec.Description", desired.ko.Spec.Description, nil)

	// No AWS call is expected: rm has no client, so a reshard would panic.
	if _, err := (&resourceManager{}).CustomModifyReplicationGroup(context.TODO(), desired, latest, delta); err != nil {
		t.Fatalf("member with a datastore-set shard count went to error: %v", err)
	}
	if got := *desired.ko.Spec.NumNodeGroups; got != 2 {
		t.Errorf("NumNodeGroups = %d, want the declared 2 left in spec", got)
	}
}

func TestDisableFailoverFirst(t *testing.T) {
	for name, grgID := range map[string]*string{"member": aws.String("sgaui-grg"), "standalone": nil} {
		t.Run(name, func(t *testing.T) {
			desired := newMemberTestRG(grgID)
			desired.ko.Spec.AutomaticFailoverEnabled = aws.Bool(false)
			latest := newMemberTestRG(grgID)
			latest.ko.Status.AutomaticFailover = aws.String("enabled")
			// The caller also requires the delta, which a member never carries.
			delta := ackcompare.NewDelta()
			delta.Add("Spec.AutomaticFailoverEnabled", desired.ko.Spec.AutomaticFailoverEnabled, latest.ko.Status.AutomaticFailover)
			dropDatastoreOwnedDifferences(delta, desired, latest)
			got := disableFailoverFirst(desired, latest) && delta.DifferentAt("Spec.AutomaticFailoverEnabled")
			if want := grgID == nil; got != want {
				t.Errorf("failover-first = %v, want %v", got, want)
			}
		})
	}
}

func TestCustomModifyReplicationGroupSetOutput_MemberKeepsDeclaredValues(t *testing.T) {
	desired, _ := memberDeltaFixtures(aws.String("sgaui-grg"))
	resp := &svcsdk.ModifyReplicationGroupOutput{ReplicationGroup: &svcsdktypes.ReplicationGroup{}}
	// What the generated output code writes from the response.
	ko := desired.ko.DeepCopy()
	ko.Spec.CacheNodeType = aws.String("cache.r6g.xlarge")
	ko.Spec.Engine = aws.String("valkey")
	ko.Spec.TransitEncryptionEnabled = aws.Bool(true)

	got, err := (&resourceManager{}).CustomModifyReplicationGroupSetOutput(context.TODO(), desired, resp, ko)
	if err != nil {
		t.Fatal(err)
	}
	if *got.Spec.Engine != "redis" || *got.Spec.TransitEncryptionEnabled || *got.Spec.CacheNodeType != "cache.r6g.large" {
		t.Errorf("AWS values written into spec: engine=%s tls=%v nodeType=%s",
			*got.Spec.Engine, *got.Spec.TransitEncryptionEnabled, *got.Spec.CacheNodeType)
	}
}

func TestRestoreDatastoreOwnedSpec(t *testing.T) {
	desired, latest := memberDeltaFixtures(aws.String("sgaui-grg"))
	desired.ko.Spec.NodeGroupConfiguration = []*svcapitypes.NodeGroupConfiguration{{NodeGroupID: aws.String("0001")}}
	updated := latest.ko.DeepCopy()
	updated.Spec.ReplicasPerNodeGroup = aws.Int64(3)

	restoreDatastoreOwnedSpec(desired.ko, updated)
	want := desired.ko.Spec.DeepCopy()
	want.Description = updated.Spec.Description
	want.ReplicasPerNodeGroup = aws.Int64(3)
	if !equality.Semantic.DeepEqual(*want, updated.Spec) {
		t.Errorf("owned fields not restored, or other fields touched:\n%+v", updated.Spec)
	}
	*desired.ko.Spec.NodeGroupConfiguration[0].NodeGroupID = "changed"
	if *updated.Spec.NodeGroupConfiguration[0].NodeGroupID != "0001" {
		t.Error("restored NodeGroupConfiguration aliases desired")
	}
}

func TestCustomModifyReplicationGroupSetOutput_SetsMemberAdvisory(t *testing.T) {
	desired := newMemberTestRG(aws.String("sgaui-grg"))
	resp := &svcsdk.ModifyReplicationGroupOutput{ReplicationGroup: &svcsdktypes.ReplicationGroup{}}
	// The runtime clears conditions before an update, so ko arrives without them.
	ko := desired.ko.DeepCopy()

	got, err := (&resourceManager{}).CustomModifyReplicationGroupSetOutput(context.TODO(), desired, resp, ko)
	if err != nil {
		t.Fatal(err)
	}
	if ackcondition.AdvisoryWithReason(&resource{ko: got}, datastoreMemberAdvisoryReason) == nil {
		t.Error("member advisory dropped from the update result")
	}
}

func TestSyncGlobalDatastoreMembershipAnnotation(t *testing.T) {
	latest := newMemberTestRG(nil)
	syncGlobalDatastoreMembershipAnnotation(newMemberTestRG(aws.String("sgaui-grg")), latest)
	if got := latest.ko.GetAnnotations()[AnnotationGlobalDatastoreMember]; got != "sgaui-grg" {
		t.Fatalf("annotation = %q, want sgaui-grg while a member", got)
	}
	syncGlobalDatastoreMembershipAnnotation(newMemberTestRG(nil), latest)
	if _, ok := latest.ko.GetAnnotations()[AnnotationGlobalDatastoreMember]; ok {
		t.Error("annotation kept after leaving with nothing stale")
	}
}

func TestCustomModifyReplicationGroup_StaleAfterLeavingDatastore(t *testing.T) {
	desired := newMemberTestRG(nil)
	desired.ko.SetAnnotations(map[string]string{AnnotationGlobalDatastoreMember: "sgaui-grg"})
	desired.ko.Spec.CacheNodeType = aws.String("cache.r6g.large")
	desired.ko.Spec.EngineVersion = aws.String("6.2")
	latest := availableRG(nil, 1)

	delta := ackcompare.NewDelta()
	delta.Add("Spec.CacheNodeType", desired.ko.Spec.CacheNodeType, aws.String("cache.r6g.xlarge"))
	delta.Add("Spec.EngineVersion", desired.ko.Spec.EngineVersion, aws.String("7.1"))
	delta.Add("Spec.PrimaryClusterID", nil, nil)

	// rm has no client, so any AWS call would panic.
	_, err := (&resourceManager{}).CustomModifyReplicationGroup(context.TODO(), desired, latest, delta)
	var terminal *ackerr.TerminalError
	if !errors.As(err, &terminal) {
		t.Fatalf("err = %v, want a terminal error", err)
	}
	for _, want := range []string{"sgaui-grg", "Spec.CacheNodeType", "Spec.EngineVersion"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "PrimaryClusterID") {
		t.Error("primaryClusterID reported as stale; its difference comes from a node failover")
	}

	// With only non-managed differences the update proceeds.
	delta = ackcompare.NewDelta()
	delta.Add("Spec.Description", aws.String("new"), aws.String("old"))
	if err := staleAfterLeavingDatastore(desired, latest, delta); err != nil {
		t.Errorf("non-managed change refused: %v", err)
	}
}

// If the reconcile's first read still saw the group as a member, the update gate
// never checked for stale values, so the annotation must survive.
func TestSyncGlobalDatastoreMembershipAnnotation_KeptWhenFirstReadWasMember(t *testing.T) {
	latest := newMemberTestRG(aws.String("sgaui-grg"))
	latest.ko.SetAnnotations(map[string]string{AnnotationGlobalDatastoreMember: "sgaui-grg"})
	syncGlobalDatastoreMembershipAnnotation(newMemberTestRG(nil), latest)
	if _, ok := latest.ko.GetAnnotations()[AnnotationGlobalDatastoreMember]; !ok {
		t.Error("annotation removed although the update gate saw a member")
	}
}

func TestDropDatastoreOwnedDifferences_UnsetLockedFieldsDropped(t *testing.T) {
	desired := newMemberTestRG(aws.String("sgaui-grg"))
	latest := newMemberTestRG(aws.String("sgaui-grg"))
	delta := ackcompare.NewDelta()
	delta.Add("Spec.TransitEncryptionEnabled", nil, aws.Bool(true))
	delta.Add("Spec.Durability", nil, aws.String("disabled"))
	dropDatastoreOwnedDifferences(delta, desired, latest)
	if delta.DifferentAt("Spec") {
		t.Errorf("unset locked fields left in delta: %v", delta.Differences)
	}
}

func TestStaleAfterLeavingDatastore_ShardCount(t *testing.T) {
	desired := newMemberTestRG(nil)
	desired.ko.SetAnnotations(map[string]string{AnnotationGlobalDatastoreMember: "sgaui-grg"})
	desired.ko.Spec.NodeGroupConfiguration = []*svcapitypes.NodeGroupConfiguration{{}}
	latest := availableRG(nil, 2)

	delta := ackcompare.NewDelta()
	delta.Add("Spec.NumNodeGroups", aws.Int64(1), aws.Int64(2))
	delta.Add("Spec.NodeGroupConfiguration", desired.ko.Spec.NodeGroupConfiguration, nil)
	err := staleAfterLeavingDatastore(desired, latest, delta)
	if err == nil || !strings.Contains(err.Error(), "Spec.NumNodeGroups") ||
		!strings.Contains(err.Error(), "Spec.NodeGroupConfiguration") {
		t.Errorf("err = %v, want both shard fields named", err)
	}
}

func TestStaleAfterLeavingDatastore_IgnoresUndeclared_FlagsAMVU(t *testing.T) {
	desired := newMemberTestRG(nil)
	desired.ko.SetAnnotations(map[string]string{AnnotationGlobalDatastoreMember: "sgaui-grg"})
	latest := availableRG(nil, 1)

	delta := ackcompare.NewDelta()
	delta.Add("Spec.CacheNodeType", desired.ko.Spec.CacheNodeType, aws.String("cache.r6g.xlarge")) // undeclared
	if err := staleAfterLeavingDatastore(desired, latest, delta); err != nil {
		t.Errorf("undeclared field reported as stale: %v", err)
	}

	desired.ko.Spec.AutoMinorVersionUpgrade = aws.Bool(true)
	delta.Add("Spec.AutoMinorVersionUpgrade", desired.ko.Spec.AutoMinorVersionUpgrade, aws.Bool(false))
	err := staleAfterLeavingDatastore(desired, latest, delta)
	if err == nil || !strings.Contains(err.Error(), "Spec.AutoMinorVersionUpgrade") {
		t.Errorf("err = %v, want a stale error naming Spec.AutoMinorVersionUpgrade", err)
	}
}

// A secondary declared through spec.globalReplicationGroupID keeps its managed
// differences once it has left, so the stale check sees them.
func TestNewResourceDelta_LeftSecondaryKeepsManagedDifferences(t *testing.T) {
	desired, latest := memberDeltaFixtures(nil)
	desired.ko.Spec.GlobalReplicationGroupID = aws.String("sgaui-grg")
	desired.ko.SetAnnotations(map[string]string{AnnotationGlobalDatastoreMember: "sgaui-grg"})
	latest.ko.Status.Status = aws.String("available")

	delta := newResourceDelta(desired, latest)
	if !delta.DifferentAt("Spec.EngineVersion") {
		t.Fatal("EngineVersion difference dropped after the group left")
	}
	err := staleAfterLeavingDatastore(desired, latest, delta)
	if err == nil || !strings.Contains(err.Error(), "Spec.EngineVersion") {
		t.Errorf("err = %v, want a stale error naming Spec.EngineVersion", err)
	}

	// With the annotation gone, a group AWS reports as standalone keeps a
	// cacheNodeType edit in the delta.
	desired.ko.SetAnnotations(nil)
	if !newResourceDelta(desired, latest).DifferentAt("Spec.CacheNodeType") {
		t.Error("a cacheNodeType edit on a group that left must stay in the delta")
	}
}
