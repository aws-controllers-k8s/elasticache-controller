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
	"fmt"
	"strings"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/elasticache"
	corev1 "k8s.io/api/core/v1"

	svcapitypes "github.com/aws-controllers-k8s/elasticache-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/elasticache-controller/pkg/common"
)

// AWS rejects changing any of these fields through ModifyReplicationGroup on a
// Global Datastore member, primary or secondary, even to the current value.

// datastoreManagedSpecPaths are the fields the GlobalReplicationGroup changes for
// every member. While the group is a member, differences on them are ignored and
// the declared values are left in spec. The shard count in
// NodeGroupConfiguration is managed too; per-shard replica settings are not, so
// that field is handled separately. PrimaryClusterID is here because its
// difference comes from comparing the declared node with the current primary
// node, so a failover inside the group produces one without any edit.
// AutoMinorVersionUpgrade has no GlobalReplicationGroup API either, but AWS
// changes it when a group joins, so a difference on it is not a user edit.
var datastoreManagedSpecPaths = []string{
	"Spec.AutoMinorVersionUpgrade",
	"Spec.CacheNodeType",
	"Spec.CacheParameterGroupName",
	"Spec.Engine",
	"Spec.EngineVersion",
	"Spec.AutomaticFailoverEnabled",
	"Spec.NumNodeGroups",
	"Spec.PrimaryClusterID",
}

// memberLockedSpecPaths are the fields nothing can change while the group is a
// member: the GlobalReplicationGroup has no API for them. A change to one is
// sent, so AWS's rejection surfaces on the resource instead of the edit being
// silently ignored; an unchanged value is never sent.
var memberLockedSpecPaths = []string{
	"Spec.TransitEncryptionEnabled",
	"Spec.Durability",
}

// isGlobalDatastoreMember reports whether AWS lists the replication group as a
// member of a Global Datastore. It keys off observed status rather than the
// member's role or spec: roles swap on failover, and a primary joins through
// CreateGlobalReplicationGroup without anything in its own spec changing.
func isGlobalDatastoreMember(r *resource) bool {
	info := r.ko.Status.GlobalReplicationGroupInfo
	return info != nil && info.GlobalReplicationGroupID != nil &&
		*info.GlobalReplicationGroupID != ""
}

// dropDatastoreOwnedDifferences removes the datastore-managed differences from a
// member's delta, so they never trigger an update. It runs last in modifyDelta,
// after the differences modifyDelta itself adds.
func dropDatastoreOwnedDifferences(
	delta *ackcompare.Delta,
	desired *resource,
	latest *resource,
) {
	if !isGlobalDatastoreMember(latest) {
		return
	}
	for _, path := range datastoreManagedSpecPaths {
		if delta.DifferentAt(path) {
			common.RemoveFromDelta(delta, path)
		}
	}
	// A locked field the manifest leaves unset is not an edit. Sending nothing
	// would never clear the difference, so it is dropped rather than retried.
	if delta.DifferentAt("Spec.TransitEncryptionEnabled") && desired.ko.Spec.TransitEncryptionEnabled == nil {
		common.RemoveFromDelta(delta, "Spec.TransitEncryptionEnabled")
	}
	if delta.DifferentAt("Spec.Durability") && desired.ko.Spec.Durability == nil {
		common.RemoveFromDelta(delta, "Spec.Durability")
	}
	// Status is the reliable shard count: the read path does not rebuild
	// Spec.NodeGroupConfiguration.
	ngc := desired.ko.Spec.NodeGroupConfiguration
	if delta.DifferentAt("Spec.NodeGroupConfiguration") && ngc != nil &&
		len(ngc) != len(latest.ko.Status.NodeGroups) {
		common.RemoveFromDelta(delta, "Spec.NodeGroupConfiguration")
	}
}

// restoreDatastoreOwnedSpec copies the declared datastore-owned values from
// desired onto an update result. The update responses report the values AWS
// holds, and the runtime patches the result into the CR, so without this an
// unrelated update on a member would write the datastore's values into spec.
func restoreDatastoreOwnedSpec(
	desired *svcapitypes.ReplicationGroup,
	updated *svcapitypes.ReplicationGroup,
) {
	d := desired.Spec.DeepCopy()
	updated.Spec.CacheNodeType = d.CacheNodeType
	updated.Spec.CacheParameterGroupName = d.CacheParameterGroupName
	updated.Spec.Engine = d.Engine
	updated.Spec.EngineVersion = d.EngineVersion
	updated.Spec.AutomaticFailoverEnabled = d.AutomaticFailoverEnabled
	updated.Spec.AutoMinorVersionUpgrade = d.AutoMinorVersionUpgrade
	updated.Spec.TransitEncryptionEnabled = d.TransitEncryptionEnabled
	updated.Spec.Durability = d.Durability
	updated.Spec.NumNodeGroups = d.NumNodeGroups
	updated.Spec.NodeGroupConfiguration = d.NodeGroupConfiguration
	updated.Spec.PrimaryClusterID = d.PrimaryClusterID
}

// stripDatastoreOwnedInput removes the datastore-owned fields from a
// ModifyReplicationGroup request for a member. The generated payload sends
// every spec field that is set, regardless of the delta, so without this any
// member update is rejected. A member-locked field is kept when it changed, so
// AWS's rejection reaches the user.
func stripDatastoreOwnedInput(
	input *svcsdk.ModifyReplicationGroupInput,
	latest *resource,
	delta *ackcompare.Delta,
) {
	if !isGlobalDatastoreMember(latest) {
		return
	}
	input.CacheNodeType = nil
	input.CacheParameterGroupName = nil
	input.Engine = nil
	input.EngineVersion = nil
	input.AutomaticFailoverEnabled = nil
	input.PrimaryClusterId = nil
	input.AutoMinorVersionUpgrade = nil
	if !delta.DifferentAt("Spec.TransitEncryptionEnabled") {
		input.TransitEncryptionEnabled = nil
		input.TransitEncryptionMode = ""
	}
	if !delta.DifferentAt("Spec.Durability") {
		input.Durability = ""
	}
}

// AnnotationGlobalDatastoreMember records the Global Datastore a replication
// group belongs to. Nothing else survives into the reconcile after the group
// leaves: the runtime replaces status with what AWS reports and clears
// conditions. The annotation is what lets that reconcile report the declared
// datastore-managed values as stale instead of sending them.
var AnnotationGlobalDatastoreMember = svcapitypes.AnnotationPrefix + "global-replication-group-id"

// syncGlobalDatastoreMembershipAnnotation runs during late initialization, which
// persists metadata on every reconcile, update or not. It sets the annotation
// while the group is a member. Once the group has left, reaching late
// initialization means no update was refused for stale values, since that
// returns before it, so the annotation is removed. Removal needs both reads in
// the reconcile to agree: if only the second one saw the group leave, the
// update gate never checked for stale values.
func syncGlobalDatastoreMembershipAnnotation(
	observed acktypes.AWSResource,
	latest acktypes.AWSResource,
) {
	obs := observed.(*resource)
	lat := latest.(*resource)
	ko := lat.ko
	annotations := ko.GetAnnotations()
	if isGlobalDatastoreMember(obs) {
		id := *obs.ko.Status.GlobalReplicationGroupInfo.GlobalReplicationGroupID
		if annotations[AnnotationGlobalDatastoreMember] == id {
			return
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[AnnotationGlobalDatastoreMember] = id
		ko.SetAnnotations(annotations)
		return
	}
	if _, ok := annotations[AnnotationGlobalDatastoreMember]; ok && !isGlobalDatastoreMember(lat) {
		delete(annotations, AnnotationGlobalDatastoreMember)
		ko.SetAnnotations(annotations)
	}
}

// leftGlobalDatastore reports whether the annotation records a datastore the
// group is no longer a member of.
func leftGlobalDatastore(desired *resource, latest *resource) bool {
	_, ok := desired.ko.GetAnnotations()[AnnotationGlobalDatastoreMember]
	return ok && !isGlobalDatastoreMember(latest)
}

// declaredDifference reports whether delta differs at path on a value the
// manifest sets; a nil-vs-value difference on an undeclared field is not stale.
func declaredDifference(delta *ackcompare.Delta, path string) bool {
	for _, d := range delta.Differences {
		if d.Path.Contains(path) && !ackcompare.IsNil(d.A) {
			return true
		}
	}
	return false
}

// staleAfterLeavingDatastore returns a terminal error when the group has left
// the Global Datastore named by its annotation and the delta still carries
// datastore-managed fields. Those values predate the datastore's changes, and
// sending them would downgrade or reshard the now-standalone group, so the
// update is refused until the spec is updated. PrimaryClusterID is left out:
// its difference comes from a node failover, not from the datastore.
func staleAfterLeavingDatastore(
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) error {
	if !leftGlobalDatastore(desired, latest) {
		return nil
	}
	id := desired.ko.GetAnnotations()[AnnotationGlobalDatastoreMember]
	stale := []string{}
	for _, path := range datastoreManagedSpecPaths {
		// AutoMinorVersionUpgrade is changed by AWS at join and harmless to resend.
		if path == "Spec.PrimaryClusterID" || path == "Spec.AutoMinorVersionUpgrade" {
			continue
		}
		if declaredDifference(delta, path) {
			stale = append(stale, path)
		}
	}
	ngc := desired.ko.Spec.NodeGroupConfiguration
	if ngc != nil && delta.DifferentAt("Spec.NodeGroupConfiguration") &&
		len(ngc) != len(latest.ko.Status.NodeGroups) {
		stale = append(stale, "Spec.NodeGroupConfiguration")
	}
	if len(stale) == 0 {
		return nil
	}
	return ackerr.NewTerminalError(fmt.Errorf(
		"the replication group is no longer a member of Global Datastore %s, and %s "+
			"still hold values from before it left; update them to the values AWS "+
			"reports before any other change is applied",
		id, strings.Join(stale, ", ")))
}

// datastoreMemberAdvisoryReason keys the ACK.Advisory condition that tells
// users a member's datastore-owned fields are not applied.
const datastoreMemberAdvisoryReason = "GlobalDatastoreMember"

// syncDatastoreMemberAdvisory sets the advisory while the group is a Global
// Datastore member and removes it once the group leaves.
func syncDatastoreMemberAdvisory(ko *svcapitypes.ReplicationGroup) {
	r := &resource{ko: ko}
	if isGlobalDatastoreMember(r) {
		msg := fmt.Sprintf("Member of Global Datastore %s: cacheNodeType, "+
			"cacheParameterGroupName, engine, engineVersion, automaticFailoverEnabled, "+
			"autoMinorVersionUpgrade, primaryClusterID and the shard count are managed by the GlobalReplicationGroup, "+
			"and their declared values are not applied while the group is a member. "+
			"transitEncryptionEnabled and durability cannot be "+
			"changed while the group is a member. After it leaves the datastore, updates "+
			"are refused until the managed fields are set to the values AWS reports.",
			*ko.Status.GlobalReplicationGroupInfo.GlobalReplicationGroupID)
		// SetAdvisory stamps a new transition time, so only call it on a change.
		if c := ackcondition.AdvisoryWithReason(r, datastoreMemberAdvisoryReason); c != nil &&
			c.Status == corev1.ConditionTrue && c.Message != nil && *c.Message == msg {
			return
		}
		reason := datastoreMemberAdvisoryReason
		ackcondition.SetAdvisory(r, corev1.ConditionTrue, &msg, &reason)
		return
	}
	if ackcondition.AdvisoryWithReason(r, datastoreMemberAdvisoryReason) == nil {
		return
	}
	kept := []*ackv1alpha1.Condition{}
	for _, c := range ko.Status.Conditions {
		if c.Type == ackv1alpha1.ConditionTypeAdvisory && c.Reason != nil &&
			*c.Reason == datastoreMemberAdvisoryReason {
			continue
		}
		kept = append(kept, c)
	}
	ko.Status.Conditions = kept
}
