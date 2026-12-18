package clustering

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	agent "github.com/cybozu-go/moco-agent/proto"
	mocov1beta2 "github.com/cybozu-go/moco/api/v1beta2"
	"github.com/cybozu-go/moco/pkg/dbop"
	"github.com/cybozu-go/moco/pkg/password"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
)

var errPollFailed = errors.New("connection refused")

// cloneWaitOperator reports a MySQL instance that restarts after clone.
// GetStatus fails until the instance comes back.
type cloneWaitOperator struct {
	dbop.Operator // methods that configureReplica does not call panic

	// failPolls is the number of GetStatus calls that fail before one succeeds.
	// A negative value means the instance never comes back.
	failPolls int
	// onPoll, if set, is called on every GetStatus call.
	onPoll func(polls int)

	polls             int
	gtidChecked       bool
	replicaConfigured bool
}

func (o *cloneWaitOperator) Name() string { return "replica" }

func (o *cloneWaitOperator) Close() error { return nil }

func (o *cloneWaitOperator) GetStatus(context.Context) (*dbop.MySQLInstanceStatus, error) {
	o.polls++
	if o.onPoll != nil {
		o.onPoll(o.polls)
	}
	if o.failPolls < 0 || o.polls <= o.failPolls {
		return nil, errPollFailed
	}
	return &dbop.MySQLInstanceStatus{}, nil
}

func (o *cloneWaitOperator) SubtractGTID(context.Context, string, string) (string, error) {
	o.gtidChecked = true
	return "", nil
}

func (o *cloneWaitOperator) ConfigureReplica(context.Context, dbop.AccessInfo, bool) error {
	o.replicaConfigured = true
	return nil
}

type cloneWaitAgent struct {
	agent.AgentClient
}

func (cloneWaitAgent) Close() error { return nil }

func (cloneWaitAgent) Clone(context.Context, *agent.CloneRequest, ...grpc.CallOption) (*agent.CloneResponse, error) {
	return &agent.CloneResponse{}, nil
}

type cloneWaitAgentFactory struct{}

func (cloneWaitAgentFactory) New(context.Context, *mocov1beta2.MySQLCluster, int) (AgentConn, error) {
	return cloneWaitAgent{}, nil
}

// newCloneWaitStatusSet returns a StatusSet where instance 1 is an empty replica
// that configureReplica will clone from the primary (instance 0).
func newCloneWaitStatusSet(t *testing.T, op dbop.Operator) *StatusSet {
	t.Helper()

	passwd, err := password.NewMySQLPassword()
	if err != nil {
		t.Fatalf("failed to generate a password: %v", err)
	}

	cluster := &mocov1beta2.MySQLCluster{}
	cluster.Name = "test"
	cluster.Namespace = "ns"
	cluster.Spec.Replicas = 2

	primary := &dbop.MySQLInstanceStatus{}
	primary.GlobalVariables.ExecutedGTID = "uuid:1-5"

	// An empty gtid_executed with no replica status makes configureReplica clone the data.
	replica := &dbop.MySQLInstanceStatus{}
	replica.GlobalVariables.SuperReadOnly = true

	primaryPod := &corev1.Pod{}
	primaryPod.Status.PodIP = "10.0.0.1"

	return &StatusSet{
		Primary:      0,
		Cluster:      cluster,
		Password:     passwd,
		Pods:         []*corev1.Pod{primaryPod, {}},
		DBOps:        []dbop.Operator{nil, op},
		MySQLStatus:  []*dbop.MySQLInstanceStatus{primary, replica},
		ExecutedGTID: "uuid:1-5",
	}
}

func TestConfigureReplicaWaitsForRestartAfterClone(t *testing.T) {
	origWait, origInterval := waitForCloneRestartDuration, cloneRestartPollInterval
	waitForCloneRestartDuration = 0
	cloneRestartPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		waitForCloneRestartDuration = origWait
		cloneRestartPollInterval = origInterval
	})

	tests := []struct {
		name      string
		failPolls int
		wantPolls int
		wantErr   bool
	}{
		{name: "the first poll succeeds", failPolls: 0, wantPolls: 1},
		{name: "a poll succeeds after some failures", failPolls: 3, wantPolls: 4},
		{name: "the last poll succeeds", failPolls: 59, wantPolls: 60},
		{name: "every poll fails", failPolls: -1, wantPolls: 60, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := &cloneWaitOperator{failPolls: tt.failPolls}
			ss := newCloneWaitStatusSet(t, op)
			p := &managerProcess{recorder: record.NewFakeRecorder(10), agentf: cloneWaitAgentFactory{}}

			redo, err := p.configureReplica(context.Background(), ss, 1)

			if op.polls != tt.wantPolls {
				t.Errorf("GetStatus was called %d times, want %d", op.polls, tt.wantPolls)
			}

			if !tt.wantErr {
				if err != nil {
					t.Fatalf("configureReplica returned an error: %v", err)
				}
				if !redo {
					t.Error("configureReplica did not request a redo after cloning")
				}
				if !op.gtidChecked || !op.replicaConfigured {
					t.Errorf("replication was not set up after the instance came back: gtidChecked=%v, replicaConfigured=%v", op.gtidChecked, op.replicaConfigured)
				}
				return
			}

			if err == nil {
				t.Fatal("configureReplica returned no error after every poll failed")
			}
			if !errors.Is(err, errPollFailed) {
				t.Errorf("the error does not wrap the last polling error: %v", err)
			}
			if !strings.Contains(err.Error(), "instance 1") {
				t.Errorf("the error does not identify the replica: %v", err)
			}
			if redo {
				t.Error("configureReplica requested a redo together with an error")
			}
			if op.gtidChecked || op.replicaConfigured {
				t.Errorf("replication setup continued after every poll failed: gtidChecked=%v, replicaConfigured=%v", op.gtidChecked, op.replicaConfigured)
			}
		})
	}
}

func TestConfigureReplicaStopsWaitingWhenContextIsCanceled(t *testing.T) {
	origWait, origInterval := waitForCloneRestartDuration, cloneRestartPollInterval
	waitForCloneRestartDuration = 0
	cloneRestartPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		waitForCloneRestartDuration = origWait
		cloneRestartPollInterval = origInterval
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	op := &cloneWaitOperator{failPolls: -1}
	op.onPoll = func(polls int) {
		if polls == 3 {
			cancel()
		}
	}
	ss := newCloneWaitStatusSet(t, op)
	p := &managerProcess{recorder: record.NewFakeRecorder(10), agentf: cloneWaitAgentFactory{}}

	_, err := p.configureReplica(ctx, ss, 1)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("configureReplica returned %v, want context.Canceled", err)
	}
	if op.polls != 3 {
		t.Errorf("GetStatus was called %d times after cancellation, want 3", op.polls)
	}
	if op.gtidChecked || op.replicaConfigured {
		t.Errorf("replication setup continued after cancellation: gtidChecked=%v, replicaConfigured=%v", op.gtidChecked, op.replicaConfigured)
	}
}
