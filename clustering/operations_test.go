package clustering

import (
	"context"
	"strings"
	"testing"

	agent "github.com/cybozu-go/moco-agent/proto"
	mocov1beta2 "github.com/cybozu-go/moco/api/v1beta2"
	"github.com/cybozu-go/moco/pkg/constants"
	"github.com/cybozu-go/moco/pkg/dbop"
	"github.com/cybozu-go/moco/pkg/password"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
)

// After a successful clone, configureReplica polls GetStatus and must keep
// that result for both SubtractGTID and the replication configuration check.
// The pre-clone status still has an empty gtid_executed and nil ReplicaStatus.
func TestConfigureReplicaUsesPostCloneStatus(t *testing.T) {
	origWait := waitForCloneRestartDuration
	waitForCloneRestartDuration = 0
	t.Cleanup(func() {
		waitForCloneRestartDuration = origWait
	})

	// Use distinct UUIDs because mockOperator subtracts whole comma-separated
	// entries without interpreting GTID intervals.
	const (
		presentGTID  = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa:1-3"
		missingGTID  = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb:1"
		purgedGTID   = presentGTID + "," + missingGTID
		executedGTID = purgedGTID + ",cccccccc-cccc-cccc-cccc-cccccccccccc:1"
	)

	passwd, err := password.NewMySQLPassword()
	if err != nil {
		t.Fatalf("failed to generate a password: %v", err)
	}

	cluster := &mocov1beta2.MySQLCluster{}
	cluster.Name = "test"
	cluster.Namespace = "ns"
	cluster.Spec.Replicas = 2

	tests := []struct {
		name           string
		postClone      func() *dbop.MySQLInstanceStatus
		wantConfigured bool
		wantErr        string
	}{
		{
			name: "configures replication when post-clone status is unconfigured",
			postClone: func() *dbop.MySQLInstanceStatus {
				st := &dbop.MySQLInstanceStatus{}
				st.GlobalVariables.ExecutedGTID = executedGTID
				st.GlobalVariables.SuperReadOnly = true
				return st
			},
			wantConfigured: true,
		},
		{
			name: "skips ConfigureReplica when post-clone status already matches",
			postClone: func() *dbop.MySQLInstanceStatus {
				st := &dbop.MySQLInstanceStatus{}
				st.GlobalVariables.ExecutedGTID = executedGTID
				st.GlobalVariables.SuperReadOnly = true
				st.GlobalVariables.SemiSyncReplicaEnabled = true
				st.ReplicaStatus = &dbop.ReplicaStatus{
					SourceHost:       cluster.PodHostname(0),
					ReplicaIORunning: "Yes",
				}
				return st
			},
			wantConfigured: false,
		},
		{
			name: "rejects replication when the clone lacks a purged transaction",
			postClone: func() *dbop.MySQLInstanceStatus {
				st := &dbop.MySQLInstanceStatus{}
				st.GlobalVariables.ExecutedGTID = presentGTID
				st.GlobalVariables.SuperReadOnly = true
				return st
			},
			wantConfigured: false,
			wantErr:        "binlog containing transactions " + missingGTID + " required for instance 1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			primary := &dbop.MySQLInstanceStatus{}
			primary.GlobalVariables.ExecutedGTID = executedGTID
			primary.GlobalVariables.PurgedGTID = purgedGTID

			preClone := &dbop.MySQLInstanceStatus{}
			preClone.GlobalVariables.SuperReadOnly = true

			postClone := tc.postClone()
			wantExecuted := postClone.GlobalVariables.ExecutedGTID

			op := &postCloneOperator{postClone: postClone}
			ag := &postCloneAgent{}

			primaryPod := &corev1.Pod{}
			primaryPod.Status.PodIP = "10.0.0.1"

			ss := &StatusSet{
				Primary:      0,
				Cluster:      cluster,
				Password:     passwd,
				Pods:         []*corev1.Pod{primaryPod, {}},
				DBOps:        []dbop.Operator{nil, op},
				MySQLStatus:  []*dbop.MySQLInstanceStatus{primary, preClone},
				ExecutedGTID: executedGTID,
			}
			p := &managerProcess{
				recorder: record.NewFakeRecorder(10),
				agentf:   postCloneAgentFactory{conn: ag},
			}

			redo, err := p.configureReplica(context.Background(), ss, 1)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("configureReplica error = %v, want it to contain %q", err, tc.wantErr)
				}
				if redo {
					t.Fatal("configureReplica returned redo=true for a missing transaction")
				}
			} else if err != nil {
				t.Fatalf("configureReplica returned an error: %v", err)
			} else if !redo {
				t.Fatal("configureReplica returned redo=false")
			}
			if !ag.cloned {
				t.Fatal("clone was not called")
			}
			if ss.MySQLStatus[1] != postClone {
				t.Fatalf("replica status was not updated to the post-clone status: executed=%q", ss.MySQLStatus[1].GlobalVariables.ExecutedGTID)
			}
			if op.subtractSet1 != purgedGTID || op.subtractSet2 != wantExecuted {
				t.Fatalf("SubtractGTID(%q, %q), want (%q, %q)", op.subtractSet1, op.subtractSet2, purgedGTID, wantExecuted)
			}
			if op.configured != tc.wantConfigured {
				t.Fatalf("ConfigureReplica called=%v, want %v", op.configured, tc.wantConfigured)
			}
			if tc.wantConfigured {
				if op.source.Host != cluster.PodHostname(0) || op.source.Port != constants.MySQLPort || op.source.User != constants.ReplicationUser || op.source.Password != passwd.Replicator() || !op.semisync {
					t.Fatalf("ConfigureReplica called with %+v semisync=%v", op.source, op.semisync)
				}
			}
		})
	}
}

// postCloneOperator serves the status fetched after a clone and records the
// GTID check and replication setup.
type postCloneOperator struct {
	dbop.NopOperator
	postClone    *dbop.MySQLInstanceStatus
	subtractSet1 string
	subtractSet2 string
	configured   bool
	source       dbop.AccessInfo
	semisync     bool
}

func (o *postCloneOperator) Name() string { return "replica" }

func (o *postCloneOperator) Close() error { return nil }

func (o *postCloneOperator) GetStatus(context.Context) (*dbop.MySQLInstanceStatus, error) {
	return o.postClone, nil
}

func (o *postCloneOperator) SubtractGTID(ctx context.Context, set1, set2 string) (string, error) {
	o.subtractSet1 = set1
	o.subtractSet2 = set2
	return (&mockOperator{}).SubtractGTID(ctx, set1, set2)
}

func (o *postCloneOperator) IsSubsetGTID(context.Context, string, string) (bool, error) {
	return false, nil
}

func (o *postCloneOperator) ConfigureReplica(_ context.Context, source dbop.AccessInfo, semisync bool) error {
	o.configured = true
	o.source = source
	o.semisync = semisync
	return nil
}

func (o *postCloneOperator) ConfigurePrimary(context.Context, int) error { return nil }

func (o *postCloneOperator) StopReplicaIOThread(context.Context) error { return nil }

func (o *postCloneOperator) WaitForGTID(context.Context, string, int) error { return nil }

func (o *postCloneOperator) SetReadOnly(context.Context, bool) error { return nil }

func (o *postCloneOperator) KillConnections(context.Context) error { return nil }

type postCloneAgentFactory struct {
	conn *postCloneAgent
}

func (f postCloneAgentFactory) New(context.Context, *mocov1beta2.MySQLCluster, int) (AgentConn, error) {
	return f.conn, nil
}

type postCloneAgent struct {
	cloned bool
}

func (a *postCloneAgent) Close() error { return nil }

func (a *postCloneAgent) Clone(context.Context, *agent.CloneRequest, ...grpc.CallOption) (*agent.CloneResponse, error) {
	a.cloned = true
	return &agent.CloneResponse{}, nil
}
