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
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/elasticache"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/elasticache/types"
	"github.com/aws/smithy-go/middleware"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"

	svcapitypes "github.com/aws-controllers-k8s/elasticache-controller/apis/v1alpha1"
)

func cloudWatchDetails(logGroup string) *svcapitypes.DestinationDetails {
	return &svcapitypes.DestinationDetails{
		CloudWatchLogsDetails: &svcapitypes.CloudWatchLogsDestinationDetails{LogGroup: aws.String(logGroup)},
	}
}

func logDeliveryRequest(logType, logGroup string, enabled *bool) *svcapitypes.LogDeliveryConfigurationRequest {
	return &svcapitypes.LogDeliveryConfigurationRequest{
		DestinationDetails: cloudWatchDetails(logGroup),
		DestinationType:    aws.String("cloudwatch-logs"),
		Enabled:            enabled,
		LogFormat:          aws.String("text"),
		LogType:            aws.String(logType),
	}
}

func observedLogDelivery(logType, logGroup, status string) *svcapitypes.LogDeliveryConfiguration {
	return &svcapitypes.LogDeliveryConfiguration{
		DestinationDetails: cloudWatchDetails(logGroup),
		DestinationType:    aws.String("cloudwatch-logs"),
		LogFormat:          aws.String("text"),
		LogType:            aws.String(logType),
		Status:             aws.String(status),
	}
}

func pendingLogDelivery(logType, logGroup string) *svcapitypes.PendingLogDeliveryConfiguration {
	return &svcapitypes.PendingLogDeliveryConfiguration{
		DestinationDetails: cloudWatchDetails(logGroup),
		DestinationType:    aws.String("cloudwatch-logs"),
		LogFormat:          aws.String("text"),
		LogType:            aws.String(logType),
	}
}

func TestLogDeliveryRequiresUpdate(t *testing.T) {
	tests := []struct {
		name     string
		desired  []*svcapitypes.LogDeliveryConfigurationRequest
		observed []*svcapitypes.LogDeliveryConfiguration
		pending  []*svcapitypes.PendingLogDeliveryConfiguration
		want     bool
	}{
		{
			name: "adopted group already delivering both logs",
			desired: []*svcapitypes.LogDeliveryConfigurationRequest{
				logDeliveryRequest("slow-log", "/elasticache/rg", aws.Bool(true)),
				logDeliveryRequest("engine-log", "/elasticache/rg", aws.Bool(true)),
			},
			observed: []*svcapitypes.LogDeliveryConfiguration{
				observedLogDelivery("engine-log", "/elasticache/rg", "active"),
				observedLogDelivery("slow-log", "/elasticache/rg", "active"),
			},
			want: false,
		},
		{
			name:    "enabled by default and nothing observed",
			desired: []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", nil)},
			want:    true,
		},
		{
			name:     "different log group",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/new", nil)},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/old", "active")},
			want:     true,
		},
		{
			name: "different destination type",
			desired: []*svcapitypes.LogDeliveryConfigurationRequest{{
				DestinationDetails: &svcapitypes.DestinationDetails{
					KinesisFirehoseDetails: &svcapitypes.KinesisFirehoseDestinationDetails{DeliveryStream: aws.String("stream")},
				},
				DestinationType: aws.String("kinesis-firehose"),
				LogFormat:       aws.String("json"),
				LogType:         aws.String("slow-log"),
			}},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "active")},
			want:     true,
		},
		{
			name:     "requested change still pending",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/new", nil)},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/old", "modifying")},
			pending:  []*svcapitypes.PendingLogDeliveryConfiguration{pendingLogDelivery("slow-log", "/elasticache/new")},
			want:     false,
		},
		{
			name: "type and format left unset accept what the API reports",
			desired: []*svcapitypes.LogDeliveryConfigurationRequest{{
				DestinationDetails: &svcapitypes.DestinationDetails{CloudWatchLogsDetails: &svcapitypes.CloudWatchLogsDestinationDetails{LogGroup: aws.String("/elasticache/rg")}},
				LogType:            aws.String("slow-log"),
			}},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "active")},
			want:     false,
		},
		{
			name:     "still enabling",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", nil)},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "enabling")},
			want:     false,
		},
		{
			name:     "delivery in error is not re-requested",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", nil)},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "error")},
			want:     false,
		},
		{
			name:     "being disabled while still wanted",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", nil)},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "disabling")},
			want:     true,
		},
		{
			name:     "disable requested while active",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", aws.Bool(false))},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "active")},
			want:     true,
		},
		{
			name:     "disable requested while disabling",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", aws.Bool(false))},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "disabling")},
			want:     false,
		},
		{
			name:    "disable requested and nothing observed",
			desired: []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", aws.Bool(false))},
			want:    false,
		},
		{
			name:    "disable requested while an enable is pending",
			desired: []*svcapitypes.LogDeliveryConfigurationRequest{logDeliveryRequest("slow-log", "/elasticache/rg", aws.Bool(false))},
			pending: []*svcapitypes.PendingLogDeliveryConfiguration{pendingLogDelivery("slow-log", "/elasticache/rg")},
			want:    true,
		},
		{
			name:     "request without a log type is sent so the API can reject it",
			desired:  []*svcapitypes.LogDeliveryConfigurationRequest{{DestinationType: aws.String("cloudwatch-logs")}},
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "active")},
			want:     true,
		},
		{
			name:     "nothing desired",
			observed: []*svcapitypes.LogDeliveryConfiguration{observedLogDelivery("slow-log", "/elasticache/rg", "active")},
			want:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := &resource{ko: &svcapitypes.ReplicationGroup{}}
			desired.ko.Spec.LogDeliveryConfigurations = tt.desired
			latest := &resource{ko: &svcapitypes.ReplicationGroup{}}
			latest.ko.Status.LogDeliveryConfigurations = tt.observed
			if tt.pending != nil {
				latest.ko.Status.PendingModifiedValues = &svcapitypes.ReplicationGroupPendingModifiedValues{
					LogDeliveryConfigurations: tt.pending,
				}
			}
			if got := logDeliveryRequiresUpdate(desired, latest); got != tt.want {
				t.Errorf("logDeliveryRequiresUpdate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestModifyDeltaLogDeliveryIgnoresAnnotation(t *testing.T) {
	desired := &resource{ko: &svcapitypes.ReplicationGroup{}}
	desired.ko.Spec.LogDeliveryConfigurations = []*svcapitypes.LogDeliveryConfigurationRequest{
		logDeliveryRequest("slow-log", "/elasticache/rg", aws.Bool(true)),
	}
	latest := &resource{ko: &svcapitypes.ReplicationGroup{}}
	latest.ko.Status.LogDeliveryConfigurations = []*svcapitypes.LogDeliveryConfiguration{
		observedLogDelivery("slow-log", "/elasticache/rg", "active"),
	}

	delta := newResourceDelta(desired, latest)
	if delta.DifferentAt("Spec.LogDeliveryConfigurations") {
		t.Errorf("an applied log delivery configuration must not differ without the last-requested annotation: %v", delta.Differences)
	}
}
func TestUserGroupIDsDifference(t *testing.T) {
	tests := []struct {
		name       string
		desired    []*string
		latest     []*string
		wantAdd    []string
		wantRemove []string
	}{
		{
			name:       "a group added",
			desired:    aws.StringSlice([]string{"ug-a", "ug-b"}),
			latest:     aws.StringSlice([]string{"ug-a"}),
			wantAdd:    []string{"ug-b"},
			wantRemove: nil,
		},
		{
			name:       "a group removed",
			desired:    aws.StringSlice([]string{"ug-a"}),
			latest:     aws.StringSlice([]string{"ug-a", "ug-b"}),
			wantAdd:    nil,
			wantRemove: []string{"ug-b"},
		},
		{
			name:       "a group replaced",
			desired:    aws.StringSlice([]string{"ug-b"}),
			latest:     aws.StringSlice([]string{"ug-a"}),
			wantAdd:    []string{"ug-b"},
			wantRemove: []string{"ug-a"},
		},
		{
			name:       "same groups in another order are not re-sent",
			desired:    aws.StringSlice([]string{"ug-b", "ug-a"}),
			latest:     aws.StringSlice([]string{"ug-a", "ug-b"}),
			wantAdd:    nil,
			wantRemove: nil,
		},
		{
			name:       "all groups removed",
			desired:    nil,
			latest:     aws.StringSlice([]string{"ug-a"}),
			wantAdd:    nil,
			wantRemove: []string{"ug-a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAdd, gotRemove := userGroupIDsDifference(tt.desired, tt.latest)
			if !reflect.DeepEqual(gotAdd, tt.wantAdd) || !reflect.DeepEqual(gotRemove, tt.wantRemove) {
				t.Errorf("userGroupIDsDifference() = (%v, %v), want (%v, %v)", gotAdd, gotRemove, tt.wantAdd, tt.wantRemove)
			}
		})
	}
}

// The update hook used to gate the user group changes on
// DifferentAt("UserGroupIDs"), a path that never matches the Spec.UserGroupIDs
// difference the generated delta records.
func TestUserGroupIDsDeltaPath(t *testing.T) {
	desired := &resource{ko: &svcapitypes.ReplicationGroup{}}
	desired.ko.Spec.UserGroupIDs = aws.StringSlice([]string{"ug-a", "ug-b"})
	latest := &resource{ko: &svcapitypes.ReplicationGroup{}}
	latest.ko.Spec.UserGroupIDs = aws.StringSlice([]string{"ug-a"})

	delta := newResourceDelta(desired, latest)
	if !delta.DifferentAt("Spec.UserGroupIDs") {
		t.Fatalf("expected a Spec.UserGroupIDs difference, got %v", delta.Differences)
	}
	if delta.DifferentAt("UserGroupIDs") {
		t.Errorf("DifferentAt(\"UserGroupIDs\") matched; the hook must use the Spec prefixed path")
	}
}

func userGroupResources(desired, latest []string) (*resource, *resource) {
	d := &resource{ko: &svcapitypes.ReplicationGroup{}}
	d.ko.Spec.UserGroupIDs = aws.StringSlice(desired)
	l := &resource{ko: &svcapitypes.ReplicationGroup{}}
	l.ko.Spec.UserGroupIDs = aws.StringSlice(latest)
	return d, l
}

// The query serializer writes an empty non-nil list as an explicit empty
// parameter, so a side with nothing to send has to stay nil on the input.
func TestUpdateUserGroupIDsPayload(t *testing.T) {
	tests := []struct {
		name       string
		desired    []string
		latest     []string
		wantAdd    []string
		wantRemove []string
	}{
		{"pure add leaves the remove side nil", []string{"ug-a", "ug-b"}, []string{"ug-a"}, []string{"ug-b"}, nil},
		{"pure remove leaves the add side nil", []string{"ug-a"}, []string{"ug-a", "ug-b"}, nil, []string{"ug-b"}},
		{"replace fills both sides", []string{"ug-b"}, []string{"ug-a"}, []string{"ug-b"}, []string{"ug-a"}},
		{"no difference touches neither side", []string{"ug-a"}, []string{"ug-a"}, nil, nil},
	}
	rm := &resourceManager{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired, latest := userGroupResources(tt.desired, tt.latest)
			input := &svcsdk.ModifyReplicationGroupInput{}
			rm.updateUserGroupIDsPayload(input, desired, latest, newResourceDelta(desired, latest))
			if !reflect.DeepEqual(input.UserGroupIdsToAdd, tt.wantAdd) || !reflect.DeepEqual(input.UserGroupIdsToRemove, tt.wantRemove) {
				t.Errorf("input = (%#v, %#v), want (%#v, %#v)", input.UserGroupIdsToAdd, input.UserGroupIdsToRemove, tt.wantAdd, tt.wantRemove)
			}
		})
	}
}

// ModifyReplicationGroup applies the user group change asynchronously and its
// response still lists the previous groups. The stale list must not reach the
// spec, or the next reconcile swaps the groups back.
func TestCustomModifyReplicationGroupSetOutputKeepsDesiredUserGroupIDs(t *testing.T) {
	desired, _ := userGroupResources([]string{"ug-b"}, nil)
	ko := desired.ko.DeepCopy()
	ko.Spec.UserGroupIDs = aws.StringSlice([]string{"ug-a"})
	resp := &svcsdk.ModifyReplicationGroupOutput{ReplicationGroup: &svcsdktypes.ReplicationGroup{
		ReplicationGroupId: aws.String("rg"),
		Status:             aws.String("modifying"),
		UserGroupIds:       []string{"ug-a"},
	}}

	rm := &resourceManager{}
	out, err := rm.CustomModifyReplicationGroupSetOutput(context.Background(), desired, resp, ko)
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToStringSlice(out.Spec.UserGroupIDs); !reflect.DeepEqual(got, []string{"ug-b"}) {
		t.Errorf("Spec.UserGroupIDs = %v, want the desired [ug-b]", got)
	}
}

// stubSDKClient returns an ElastiCache client whose operations never reach the
// network: each call is answered by respond, and its input is recorded in calls
// under the operation name.
func stubSDKClient(calls map[string]interface{}, respond func(op string) interface{}) *svcsdk.Client {
	return svcsdk.New(svcsdk.Options{
		Region:      "us-west-2",
		Credentials: aws.AnonymousCredentials{},
		APIOptions: []func(*middleware.Stack) error{
			func(s *middleware.Stack) error {
				return s.Initialize.Add(middleware.InitializeMiddlewareFunc("stub",
					func(ctx context.Context, in middleware.InitializeInput, _ middleware.InitializeHandler) (
						middleware.InitializeOutput, middleware.Metadata, error,
					) {
						op := middleware.GetOperationName(ctx)
						calls[op] = in.Parameters
						return middleware.InitializeOutput{Result: respond(op)}, middleware.Metadata{}, nil
					}), middleware.Before)
			},
		},
	})
}

// The custom update paths (ModifyReplicationGroup for engine changes, replica
// count and shard changes) return a replication group that still reports the
// previous AutoMinorVersionUpgrade. If that value reached the spec, the runtime
// would patch it onto the CR and a change made together with one of these
// fields would be lost.
func TestCustomUpdatePathsKeepDesiredAutoMinorVersionUpgrade(t *testing.T) {
	staleRG := &svcsdktypes.ReplicationGroup{
		ReplicationGroupId:      aws.String("rg"),
		Status:                  aws.String("modifying"),
		AutoMinorVersionUpgrade: aws.Bool(false),
	}
	newPair := func() (*resource, *resource) {
		latest := &resource{ko: &svcapitypes.ReplicationGroup{
			Spec: svcapitypes.ReplicationGroupSpec{
				ReplicationGroupID:      aws.String("rg"),
				Engine:                  aws.String("valkey"),
				EngineVersion:           aws.String("8.1"),
				NumNodeGroups:           aws.Int64(1),
				ReplicasPerNodeGroup:    aws.Int64(1),
				AutoMinorVersionUpgrade: aws.Bool(false),
			},
			Status: svcapitypes.ReplicationGroupStatus{
				Status: aws.String("available"),
				NodeGroups: []*svcapitypes.NodeGroup{{
					NodeGroupID: aws.String("0001"),
					Status:      aws.String("available"),
					NodeGroupMembers: []*svcapitypes.NodeGroupMember{
						{CacheClusterID: aws.String("rg-001")},
						{CacheClusterID: aws.String("rg-002")},
					},
				}},
			},
		}}
		desired := &resource{ko: latest.ko.DeepCopy()}
		desired.ko.Spec.AutoMinorVersionUpgrade = aws.Bool(true)
		return desired, latest
	}

	tests := []struct {
		name   string
		op     string
		change func(desired *resource)
		call   func(rm *resourceManager, desired, latest *resource) (*resource, error)
	}{
		{
			name:   "engine version change",
			op:     "ModifyReplicationGroup",
			change: func(d *resource) { d.ko.Spec.EngineVersion = aws.String("8.2") },
			call: func(rm *resourceManager, d, l *resource) (*resource, error) {
				return rm.modifyReplicationGroup(context.TODO(), d, l, newResourceDelta(d, l))
			},
		},
		{
			name:   "replica count increase",
			op:     "IncreaseReplicaCount",
			change: func(d *resource) { d.ko.Spec.ReplicasPerNodeGroup = aws.Int64(2) },
			call: func(rm *resourceManager, d, l *resource) (*resource, error) {
				return rm.increaseReplicaCount(context.TODO(), d, l)
			},
		},
		{
			name:   "replica count decrease",
			op:     "DecreaseReplicaCount",
			change: func(d *resource) { d.ko.Spec.ReplicasPerNodeGroup = aws.Int64(0) },
			call: func(rm *resourceManager, d, l *resource) (*resource, error) {
				return rm.decreaseReplicaCount(context.TODO(), d, l)
			},
		},
		{
			name:   "shard count change",
			op:     "ModifyReplicationGroupShardConfiguration",
			change: func(d *resource) { d.ko.Spec.NumNodeGroups = aws.Int64(2) },
			call: func(rm *resourceManager, d, l *resource) (*resource, error) {
				return rm.updateShardConfiguration(context.TODO(), d, l)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := map[string]interface{}{}
			rm := &resourceManager{
				metrics: ackmetrics.NewMetrics("elasticache"),
				sdkapi: stubSDKClient(calls, func(op string) interface{} {
					switch op {
					case "DescribeCacheClusters":
						return &svcsdk.DescribeCacheClustersOutput{CacheClusters: []svcsdktypes.CacheCluster{{
							CacheClusterId: aws.String("rg-001"),
						}}}
					case "ModifyReplicationGroup":
						return &svcsdk.ModifyReplicationGroupOutput{ReplicationGroup: staleRG}
					case "IncreaseReplicaCount":
						return &svcsdk.IncreaseReplicaCountOutput{ReplicationGroup: staleRG}
					case "DecreaseReplicaCount":
						return &svcsdk.DecreaseReplicaCountOutput{ReplicationGroup: staleRG}
					case "ModifyReplicationGroupShardConfiguration":
						return &svcsdk.ModifyReplicationGroupShardConfigurationOutput{ReplicationGroup: staleRG}
					}
					t.Fatalf("unexpected call to %s", op)
					return nil
				}),
			}
			desired, latest := newPair()
			tt.change(desired)

			out, err := tt.call(rm, desired, latest)
			if err != nil || out == nil {
				t.Fatalf("update returned (%v, %v)", out, err)
			}
			if _, ok := calls[tt.op]; !ok {
				t.Fatalf("%s was not called, calls: %v", tt.op, calls)
			}
			if in, ok := calls["ModifyReplicationGroup"].(*svcsdk.ModifyReplicationGroupInput); ok {
				if in.AutoMinorVersionUpgrade == nil || !*in.AutoMinorVersionUpgrade {
					t.Errorf("ModifyReplicationGroup input AutoMinorVersionUpgrade = %v, want true", in.AutoMinorVersionUpgrade)
				}
			}
			if newResourceDelta(desired, out).DifferentAt("Spec.AutoMinorVersionUpgrade") {
				t.Errorf("returned Spec.AutoMinorVersionUpgrade = %v, want the desired true", *out.ko.Spec.AutoMinorVersionUpgrade)
			}
		})
	}
}

func TestSetAnnotationsFieldsDropsLegacyLogDeliveryAnnotation(t *testing.T) {
	desired := &resource{ko: &svcapitypes.ReplicationGroup{}}
	desired.ko.Spec.CacheNodeType = aws.String("cache.t3.micro")
	desired.ko.ObjectMeta.Annotations = map[string]string{
		annotationLastRequestedLDCs: "[]",
		"keep.example.com/me":       "yes",
	}
	ko := &svcapitypes.ReplicationGroup{}

	rm := &resourceManager{}
	rm.setAnnotationsFields(desired, ko)

	if _, ok := ko.ObjectMeta.Annotations[annotationLastRequestedLDCs]; ok {
		t.Errorf("legacy log delivery annotation was kept")
	}
	if ko.ObjectMeta.Annotations["keep.example.com/me"] != "yes" {
		t.Errorf("unrelated annotation was dropped")
	}
	if ko.ObjectMeta.Annotations[AnnotationLastRequestedCNT] != "cache.t3.micro" {
		t.Errorf("cache node type annotation = %q", ko.ObjectMeta.Annotations[AnnotationLastRequestedCNT])
	}
}

func TestStripGlobalDatastoreMemberFields(t *testing.T) {
	newInput := func() *svcsdk.ModifyReplicationGroupInput {
		return &svcsdk.ModifyReplicationGroupInput{
			AutoMinorVersionUpgrade:     aws.Bool(true),
			AutomaticFailoverEnabled:    aws.Bool(true),
			CacheNodeType:               aws.String("cache.r6g.large"),
			CacheParameterGroupName:     aws.String("default.redis7"),
			Engine:                      aws.String("redis"),
			ReplicationGroupDescription: aws.String("new"),
		}
	}
	stripped := func(in *svcsdk.ModifyReplicationGroupInput) bool {
		return in.AutoMinorVersionUpgrade == nil && in.AutomaticFailoverEnabled == nil &&
			in.CacheNodeType == nil && in.CacheParameterGroupName == nil && in.Engine == nil
	}
	kept := func(in *svcsdk.ModifyReplicationGroupInput) bool {
		return in.AutoMinorVersionUpgrade != nil && in.AutomaticFailoverEnabled != nil &&
			in.CacheNodeType != nil && in.CacheParameterGroupName != nil && in.Engine != nil
	}
	rgWith := func(grgID *string, info *svcapitypes.GlobalReplicationGroupInfo) *resource {
		r := &resource{ko: &svcapitypes.ReplicationGroup{
			Spec:   svcapitypes.ReplicationGroupSpec{GlobalReplicationGroupID: grgID},
			Status: svcapitypes.ReplicationGroupStatus{GlobalReplicationGroupInfo: info},
		}}
		if info != nil {
			r.ko.Status.Status = aws.String("available")
		}
		return r
	}
	standalone := &resource{ko: &svcapitypes.ReplicationGroup{
		Status: svcapitypes.ReplicationGroupStatus{Status: aws.String("available")}}}
	role := func(r string) *svcapitypes.GlobalReplicationGroupInfo {
		return &svcapitypes.GlobalReplicationGroupInfo{
			GlobalReplicationGroupID: aws.String("abcde-grg"), GlobalReplicationGroupMemberRole: aws.String(r)}
	}

	tests := []struct {
		name    string
		desired *resource
		latest  *resource
		strip   bool
	}{
		{"spec key set", rgWith(aws.String("abcde-grg"), nil), rgWith(nil, nil), true},
		{"spec key set, nil latest", rgWith(aws.String("abcde-grg"), nil), nil, true},
		{"spec key set, left the datastore", rgWith(aws.String("abcde-grg"), nil), standalone, false},
		{"observed secondary, upper case", rgWith(nil, nil), rgWith(nil, role("SECONDARY")), true},
		{"observed secondary, lower case, spec key cleared", rgWith(nil, nil), rgWith(nil, role("secondary")), true},
		{"observed primary", rgWith(nil, nil), rgWith(nil, role("PRIMARY")), false},
		{"observed info without role", rgWith(nil, nil), rgWith(nil, &svcapitypes.GlobalReplicationGroupInfo{}), false},
		{"no membership", rgWith(nil, nil), rgWith(nil, nil), false},
		{"no membership, nil latest", rgWith(nil, nil), nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := newInput()
			stripGlobalDatastoreMemberFields(input, tt.desired, tt.latest)
			if tt.strip && !stripped(input) {
				t.Errorf("expected the five members stripped, got %+v", input)
			}
			if !tt.strip && !kept(input) {
				t.Errorf("expected all members kept, got %+v", input)
			}
			if aws.ToString(input.ReplicationGroupDescription) != "new" {
				t.Errorf("ReplicationGroupDescription must be kept, got %v", input.ReplicationGroupDescription)
			}
		})
	}
}

// observedSecondary is the membership AWS reports for a joined secondary.
func observedSecondary() *svcapitypes.GlobalReplicationGroupInfo {
	return &svcapitypes.GlobalReplicationGroupInfo{
		GlobalReplicationGroupID: aws.String("abcde-grg"), GlobalReplicationGroupMemberRole: aws.String("SECONDARY")}
}

// memberOwnedPaths lists the delta paths a secondary must never report.
var memberOwnedPaths = []string{
	"Spec.AutoMinorVersionUpgrade", "Spec.AutomaticFailoverEnabled", "Spec.CacheNodeType",
	"Spec.CacheParameterGroupName", "Spec.Engine", "Spec.EngineVersion",
}

// secondaryPair returns desired and latest as they look after AWS changed the
// member-owned values behind the user's back. mutate edits the desired side only.
func secondaryPair(grgID *string, info *svcapitypes.GlobalReplicationGroupInfo) (*resource, *resource) {
	latest := &resource{ko: &svcapitypes.ReplicationGroup{
		Spec: svcapitypes.ReplicationGroupSpec{
			ReplicationGroupID:       aws.String("rg"),
			GlobalReplicationGroupID: grgID,
			AutoMinorVersionUpgrade:  aws.Bool(false),
			AutomaticFailoverEnabled: aws.Bool(true),
			CacheNodeType:            aws.String("cache.r6g.xlarge"),
			CacheParameterGroupName:  aws.String("global-datastore-xp-s2dxmp"),
			Engine:                   aws.String("valkey"),
			Description:              aws.String("old"),
		},
		Status: svcapitypes.ReplicationGroupStatus{
			Status:                     aws.String("available"),
			AutomaticFailover:          aws.String("enabled"),
			GlobalReplicationGroupInfo: info,
			MemberClusters:             []*string{aws.String("rg-001")},
			NodeGroups: []*svcapitypes.NodeGroup{{
				NodeGroupID: aws.String("0001"),
				Status:      aws.String("available"),
				NodeGroupMembers: []*svcapitypes.NodeGroupMember{
					{CacheClusterID: aws.String("rg-001")},
				},
			}},
		},
	}}
	desired := &resource{ko: latest.ko.DeepCopy()}
	desired.ko.Spec.AutoMinorVersionUpgrade = aws.Bool(true)
	desired.ko.Spec.AutomaticFailoverEnabled = aws.Bool(false)
	desired.ko.Spec.CacheNodeType = aws.String("cache.r6g.large")
	desired.ko.Spec.CacheParameterGroupName = aws.String("default.redis7.cluster.on")
	desired.ko.Spec.Engine = aws.String("redis")
	desired.ko.Spec.EngineVersion = aws.String("7.0")
	latest.ko.Spec.EngineVersion = aws.String("7.1")
	return desired, latest
}

func TestModifyDeltaGlobalDatastoreSecondary(t *testing.T) {
	secondary := func(r string) *svcapitypes.GlobalReplicationGroupInfo {
		return &svcapitypes.GlobalReplicationGroupInfo{
			GlobalReplicationGroupID: aws.String("abcde-grg"), GlobalReplicationGroupMemberRole: aws.String(r)}
	}
	tests := []struct {
		name      string
		grgID     *string
		info      *svcapitypes.GlobalReplicationGroupInfo
		wantClean bool
	}{
		{"spec key, observed SECONDARY", aws.String("abcde-grg"), secondary("SECONDARY"), true},
		{"spec key, left the datastore", aws.String("abcde-grg"), nil, false},
		{"observed SECONDARY, spec key nil", nil, secondary("SECONDARY"), true},
		{"observed secondary, spec key nil", nil, secondary("secondary"), true},
		{"no membership", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired, latest := secondaryPair(tt.grgID, tt.info)
			delta := newResourceDelta(desired, latest)
			for _, p := range memberOwnedPaths {
				if got := delta.DifferentAt(p); got == tt.wantClean {
					t.Errorf("DifferentAt(%s) = %v, want %v", p, got, !tt.wantClean)
				}
			}
		})
	}

	// A primary member drops the same fields: the datastore manages them, and AWS
	// changes autoMinorVersionUpgrade itself when a group joins.
	t.Run("observed PRIMARY", func(t *testing.T) {
		desired, latest := secondaryPair(nil, secondary("PRIMARY"))
		delta := newResourceDelta(desired, latest)
		for _, p := range memberOwnedPaths {
			if delta.DifferentAt(p) {
				t.Errorf("%s still in a primary member's delta", p)
			}
		}
	})

	t.Run("cluster mode disabled, only the parameter group drifted", func(t *testing.T) {
		desired, latest := secondaryPair(aws.String("abcde-grg"), secondary("SECONDARY"))
		desired.ko.Spec = *latest.ko.Spec.DeepCopy()
		desired.ko.Spec.CacheParameterGroupName = aws.String("default.redis7")
		if newResourceDelta(desired, latest).DifferentAt("Spec") {
			t.Error("a drifted member-owned value alone must not produce a Spec delta")
		}
	})

	t.Run("edited member field is ignored", func(t *testing.T) {
		desired, latest := secondaryPair(aws.String("abcde-grg"), secondary("SECONDARY"))
		desired.ko.Spec = *latest.ko.Spec.DeepCopy()
		desired.ko.Spec.CacheNodeType = aws.String("cache.r6g.2xlarge")
		if newResourceDelta(desired, latest).DifferentAt("Spec") {
			t.Error("an edit to a member-owned field must be ignored on a secondary")
		}
	})

	t.Run("non-member keeps the delta for an edited field", func(t *testing.T) {
		desired, latest := secondaryPair(nil, nil)
		desired.ko.Spec = *latest.ko.Spec.DeepCopy()
		desired.ko.Spec.CacheNodeType = aws.String("cache.r6g.2xlarge")
		if !newResourceDelta(desired, latest).DifferentAt("Spec.CacheNodeType") {
			t.Error("a non-member must still report the CacheNodeType difference")
		}
	})
}

// A description edit on a secondary must reach AWS without the members the
// Global Datastore owns, even though AWS has changed their values since create.
func TestSDKUpdateStripsGlobalDatastoreMemberFields(t *testing.T) {
	desired, latest := secondaryPair(aws.String("abcde-grg"), observedSecondary())
	desired.ko.Spec = *latest.ko.Spec.DeepCopy()
	desired.ko.Spec.AutoMinorVersionUpgrade = aws.Bool(true) // stale creation-time value
	desired.ko.Spec.Description = aws.String("new")
	desired.ko.Spec.EngineVersion = nil
	latest.ko.Spec.EngineVersion = nil

	delta := newResourceDelta(desired, latest)
	if !delta.DifferentAt("Spec.Description") {
		t.Fatal("expected a Spec.Description difference")
	}
	for _, p := range memberOwnedPaths {
		if delta.DifferentAt(p) {
			t.Fatalf("delta must not report %s", p)
		}
	}

	calls := map[string]interface{}{}
	rm := &resourceManager{
		metrics: ackmetrics.NewMetrics("elasticache"),
		sdkapi: stubSDKClient(calls, func(op string) interface{} {
			if op == "ModifyReplicationGroup" {
				return &svcsdk.ModifyReplicationGroupOutput{ReplicationGroup: &svcsdktypes.ReplicationGroup{
					ARN:                aws.String("arn:aws:elasticache:us-west-2:123456789012:replicationgroup:rg"),
					ReplicationGroupId: aws.String("rg"),
					Status:             aws.String("modifying"),
				}}
			}
			t.Fatalf("unexpected call to %s", op)
			return nil
		}),
	}

	if _, err := rm.sdkUpdate(context.TODO(), desired, latest, delta); err != nil {
		t.Fatal(err)
	}
	input, ok := calls["ModifyReplicationGroup"].(*svcsdk.ModifyReplicationGroupInput)
	if !ok {
		t.Fatalf("ModifyReplicationGroup was not called, calls: %v", calls)
	}
	if input.AutoMinorVersionUpgrade != nil || input.AutomaticFailoverEnabled != nil || input.CacheNodeType != nil ||
		input.CacheParameterGroupName != nil || input.Engine != nil {
		t.Errorf("expected the five members stripped from the update payload, got %+v", input)
	}
	if aws.ToString(input.ReplicationGroupDescription) != "new" {
		t.Errorf("ReplicationGroupDescription = %v, want new", input.ReplicationGroupDescription)
	}
}

// With the delta clean, the asynchronous-rollback guard on CacheNodeType must
// not turn a member-owned difference into a terminal error.
func TestCustomModifyReplicationGroupSecondaryIgnoresCacheNodeType(t *testing.T) {
	desired, latest := secondaryPair(aws.String("abcde-grg"), observedSecondary())
	desired.ko.Spec = *latest.ko.Spec.DeepCopy()
	desired.ko.Spec.CacheNodeType = aws.String("cache.r6g.2xlarge")
	desired.ko.Spec.EngineVersion, latest.ko.Spec.EngineVersion = nil, nil
	// the last requested type equals the desired one, so a delta on it would be terminal
	desired.ko.ObjectMeta.Annotations = map[string]string{AnnotationLastRequestedCNT: "cache.r6g.2xlarge"}
	desired.ko.Spec.Description = aws.String("new")

	rm := &resourceManager{
		metrics: ackmetrics.NewMetrics("elasticache"),
		sdkapi: stubSDKClient(map[string]interface{}{}, func(op string) interface{} {
			t.Fatalf("unexpected call to %s", op)
			return nil
		}),
	}
	out, err := rm.CustomModifyReplicationGroup(context.TODO(), desired, latest, newResourceDelta(desired, latest))
	if err != nil {
		t.Fatalf("CustomModifyReplicationGroup returned %v, want no error", err)
	}
	if out != nil {
		t.Errorf("expected no custom update, got %v", out)
	}

	// control: a non-member with the same edit hits the guard
	desired.ko.Spec.GlobalReplicationGroupID = nil
	latest.ko.Spec.GlobalReplicationGroupID = nil
	latest.ko.Status.GlobalReplicationGroupInfo = nil
	if _, err := rm.CustomModifyReplicationGroup(context.TODO(), desired, latest, newResourceDelta(desired, latest)); err == nil {
		t.Error("control: a non-member must still hit the CacheNodeType guard")
	}
}

// A secondary with automaticFailoverEnabled: false has that field dropped from
// its delta, so it must not defer the replica count change to the Modify call
// that would send nothing.
func TestCustomModifyReplicationGroupSecondaryFailoverFalseScalesReplicas(t *testing.T) {
	newPair := func(grgID *string) (*resource, *resource) {
		desired, latest := secondaryPair(grgID, nil)
		if grgID != nil {
			latest.ko.Status.GlobalReplicationGroupInfo = &svcapitypes.GlobalReplicationGroupInfo{
				GlobalReplicationGroupID: grgID, GlobalReplicationGroupMemberRole: aws.String("SECONDARY")}
		}
		desired.ko.Spec = *latest.ko.Spec.DeepCopy()
		desired.ko.Spec.AutomaticFailoverEnabled = aws.Bool(false)
		desired.ko.Spec.EngineVersion, latest.ko.Spec.EngineVersion = nil, nil
		latest.ko.Spec.ReplicasPerNodeGroup = aws.Int64(1)
		desired.ko.Spec.ReplicasPerNodeGroup = aws.Int64(2)
		return desired, latest
	}
	run := func(desired, latest *resource) (map[string]interface{}, error) {
		calls := map[string]interface{}{}
		rm := &resourceManager{
			metrics: ackmetrics.NewMetrics("elasticache"),
			sdkapi: stubSDKClient(calls, func(op string) interface{} {
				return &svcsdk.IncreaseReplicaCountOutput{ReplicationGroup: &svcsdktypes.ReplicationGroup{
					ReplicationGroupId: aws.String("rg"), Status: aws.String("modifying")}}
			}),
		}
		_, err := rm.CustomModifyReplicationGroup(context.TODO(), desired, latest, newResourceDelta(desired, latest))
		return calls, err
	}

	desired, latest := newPair(aws.String("abcde-grg"))
	calls, err := run(desired, latest)
	if err != nil {
		t.Fatalf("CustomModifyReplicationGroup returned %v", err)
	}
	if calls["IncreaseReplicaCount"] == nil {
		t.Error("secondary: replica count change was not applied")
	}

	// control: an ordinary group still runs the failover change first
	desired, latest = newPair(nil)
	if !newResourceDelta(desired, latest).DifferentAt("Spec.AutomaticFailoverEnabled") {
		t.Fatal("control: a non-member's failover change must be in the delta")
	}
	calls, err = run(desired, latest)
	if err != nil {
		t.Fatalf("control: CustomModifyReplicationGroup returned %v", err)
	}
	if calls["IncreaseReplicaCount"] != nil {
		t.Error("control: a non-member must still defer to the failover change before scaling")
	}
}

func TestSetGlobalReplicationGroupID(t *testing.T) {
	info := func(id *string, role *string) *svcsdktypes.GlobalReplicationGroupInfo {
		return &svcsdktypes.GlobalReplicationGroupInfo{GlobalReplicationGroupId: id, GlobalReplicationGroupMemberRole: role}
	}
	tests := []struct {
		name string
		spec *string
		info *svcsdktypes.GlobalReplicationGroupInfo
		want *string
	}{
		{"secondary SECONDARY", nil, info(aws.String("Y"), aws.String("SECONDARY")), aws.String("Y")},
		{"secondary secondary", nil, info(aws.String("Y"), aws.String("secondary")), aws.String("Y")},
		{"primary", nil, info(aws.String("Y"), aws.String("PRIMARY")), nil},
		{"nil info", nil, nil, nil},
		{"nil id", nil, info(nil, aws.String("SECONDARY")), nil},
		{"nil role", nil, info(aws.String("Y"), nil), nil},
		{"user value kept", aws.String("X"), info(aws.String("Y"), aws.String("SECONDARY")), aws.String("X")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &resource{ko: &svcapitypes.ReplicationGroup{}}
			r.ko.Spec.GlobalReplicationGroupID = tt.spec
			setGlobalReplicationGroupID(svcsdktypes.ReplicationGroup{GlobalReplicationGroupInfo: tt.info}, r)
			if aws.ToString(r.ko.Spec.GlobalReplicationGroupID) != aws.ToString(tt.want) ||
				(r.ko.Spec.GlobalReplicationGroupID == nil) != (tt.want == nil) {
				t.Errorf("Spec.GlobalReplicationGroupID = %v, want %v", r.ko.Spec.GlobalReplicationGroupID, tt.want)
			}
		})
	}
}

// Reading a secondary fills Spec.GlobalReplicationGroupID, and that fill must
// not become a delta against a desired spec that omits the field.
func TestSDKFindSecondaryFillsGlobalReplicationGroupID(t *testing.T) {
	rm := &resourceManager{
		metrics: ackmetrics.NewMetrics("elasticache"),
		sdkapi: stubSDKClient(map[string]interface{}{}, func(op string) interface{} {
			switch op {
			case "DescribeReplicationGroups":
				return &svcsdk.DescribeReplicationGroupsOutput{ReplicationGroups: []svcsdktypes.ReplicationGroup{{
					ARN:                aws.String("arn:aws:elasticache:us-west-2:123456789012:replicationgroup:rg"),
					ReplicationGroupId: aws.String("rg"),
					Status:             aws.String("available"),
					GlobalReplicationGroupInfo: &svcsdktypes.GlobalReplicationGroupInfo{
						GlobalReplicationGroupId:         aws.String("abcde-grg"),
						GlobalReplicationGroupMemberRole: aws.String("SECONDARY"),
					},
				}}}
			case "ListAllowedNodeTypeModifications":
				return &svcsdk.ListAllowedNodeTypeModificationsOutput{}
			case "DescribeEvents":
				return &svcsdk.DescribeEventsOutput{}
			case "ListTagsForResource":
				return &svcsdk.ListTagsForResourceOutput{}
			}
			t.Fatalf("unexpected call to %s", op)
			return nil
		}),
	}
	desired := &resource{ko: &svcapitypes.ReplicationGroup{Spec: svcapitypes.ReplicationGroupSpec{
		ReplicationGroupID: aws.String("rg"),
	}}}

	latest, err := rm.sdkFind(context.TODO(), desired)
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(latest.ko.Spec.GlobalReplicationGroupID); got != "abcde-grg" {
		t.Errorf("latest Spec.GlobalReplicationGroupID = %q, want abcde-grg", got)
	}
	if newResourceDelta(desired, latest).DifferentAt("Spec.GlobalReplicationGroupID") {
		t.Error("Spec.GlobalReplicationGroupID must be compare-ignored")
	}
}

// notFoundReader fails every Get, standing in for a deleted GlobalReplicationGroup.
type notFoundReader struct{ client.Reader }

func (notFoundReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return apierrors.NewNotFound(schema.GroupResource{}, "grg")
}

func grgRefRG(status *string) *svcapitypes.ReplicationGroup {
	ko := &svcapitypes.ReplicationGroup{}
	ko.Spec.GlobalReplicationGroupRef = &ackv1alpha1.AWSResourceReferenceWrapper{
		From: &ackv1alpha1.AWSResourceReference{Name: aws.String("grg")}}
	ko.Status.Status = status
	return ko
}

func TestResolveReferences_GlobalReplicationGroupRefSkippedAfterCreate(t *testing.T) {
	ko := grgRefRG(aws.String("available"))
	_, hasRefs, err := (&resourceManager{}).ResolveReferences(context.TODO(), notFoundReader{}, &resource{ko})
	if err != nil {
		t.Fatalf("a deleted datastore blocked a created group: %v", err)
	}
	if hasRefs {
		t.Error("hasReferences = true, want false")
	}
	if ko.Spec.GlobalReplicationGroupRef == nil {
		t.Error("the reference was not restored on the spec")
	}
}

func TestResolveReferences_GlobalReplicationGroupRefResolvedBeforeCreate(t *testing.T) {
	for _, status := range []*string{nil, aws.String("creating")} {
		ko := grgRefRG(status)
		if _, _, err := (&resourceManager{}).ResolveReferences(context.TODO(), notFoundReader{}, &resource{ko}); err == nil {
			t.Errorf("status %v: missing datastore accepted before the group is created", status)
		}
		if ko.Spec.GlobalReplicationGroupRef == nil {
			t.Errorf("status %v: the reference was dropped from the spec", status)
		}
	}
}
