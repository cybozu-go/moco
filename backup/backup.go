package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	mocov1beta2 "github.com/cybozu-go/moco/api/v1beta2"
	"github.com/cybozu-go/moco/pkg/bkop"
	"github.com/cybozu-go/moco/pkg/bucket"
	"github.com/cybozu-go/moco/pkg/constants"
	"github.com/cybozu-go/moco/pkg/event"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/reference"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"
)

type BackupManager struct {
	log           logr.Logger
	client        client.Client
	cluster       *mocov1beta2.MySQLCluster
	clusterRef    *corev1.ObjectReference
	mysqlPassword string
	workDir       string
	bucket        bucket.Bucket
	threads       int

	// status fields
	startTime    time.Time
	sourceIndex  int
	status       bkop.ServerStatus
	uuidSet      map[string]string
	gtidSet      string
	dumpSize     int64
	binlogSize   int64
	workDirUsage int64
	warnings     []string
}

func NewBackupManager(cfg *rest.Config, bc bucket.Bucket, dir, ns, name, password string, threads int) (*BackupManager, error) {
	log := crlog.Log.WithName("backup")
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := mocov1beta2.AddToScheme(scheme); err != nil {
		return nil, err
	}

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("failed to create controller-runtime client: %w", err)
	}

	cluster := &mocov1beta2.MySQLCluster{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, cluster); err != nil {
		return nil, fmt.Errorf("failed to get MySQLCluster %s/%s: %w", ns, name, err)
	}

	ref, err := reference.GetReference(scheme, cluster)
	if err != nil {
		return nil, fmt.Errorf("failed to get reference for MySQLCluster: %w", err)
	}

	return &BackupManager{
		log:           log,
		client:        k8sClient,
		cluster:       cluster,
		clusterRef:    ref,
		mysqlPassword: password,
		workDir:       dir,
		bucket:        bc,
		threads:       threads,
	}, nil
}

func (bm *BackupManager) Backup(ctx context.Context) error {
	pods := &corev1.PodList{}
	if err := bm.client.List(ctx, pods, client.InNamespace(bm.cluster.Namespace), client.MatchingLabels{
		constants.LabelAppName:      constants.AppNameMySQL,
		constants.LabelAppInstance:  bm.cluster.Name,
		constants.LabelAppCreatedBy: constants.AppCreator,
	}); err != nil {
		return fmt.Errorf("failed to get pod list: %w", err)
	}

	if bm.cluster.Spec.Offline {
		return fmt.Errorf("cluster is configured to be offline %s/%s", bm.cluster.Namespace, bm.cluster.Name)
	}

	if len(pods.Items) != int(bm.cluster.Spec.Replicas) {
		return fmt.Errorf("too few Pods for %s/%s", bm.cluster.Namespace, bm.cluster.Name)
	}

	orderedPods := make([]*corev1.Pod, bm.cluster.Spec.Replicas)
	for i, pod := range pods.Items {
		fields := strings.Split(pod.Name, "-")
		index, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil {
			return fmt.Errorf("bad pod name: %s", pod.Name)
		}

		if index < 0 || index >= len(pods.Items) {
			return fmt.Errorf("index out of range: %d", index)
		}
		orderedPods[index] = &pods.Items[i]
	}

	uuidSet, err := bm.GetUUIDSet(ctx, orderedPods)
	if err != nil {
		return fmt.Errorf("failed to get server_uuid set: %w", err)
	}
	bm.uuidSet = uuidSet

	sourceIndex, doBackupBinlog, err := bm.ChoosePod(ctx, orderedPods)
	if err != nil {
		return fmt.Errorf("failed to choose source instance: %w", err)
	}
	bm.sourceIndex = sourceIndex

	op, err := newOperator(orderedPods[sourceIndex].Status.PodIP,
		constants.MySQLPort, constants.BackupUser, bm.mysqlPassword, bm.threads)
	if err != nil {
		return fmt.Errorf("failed to create operator: %w", err)
	}
	defer op.Close()

	if err := op.GetServerStatus(ctx, &bm.status); err != nil {
		return fmt.Errorf("failed to get server status: %w", err)
	}

	bm.startTime = time.Now().UTC()
	bm.log.Info("chosen source",
		"index", sourceIndex,
		"time", bm.startTime.Format(constants.BackupTimeFormat),
		"uuid", bm.status.UUID,
		"binlog", bm.status.CurrentBinlog)

	if err := bm.backupFull(ctx, op); err != nil {
		return fmt.Errorf("failed to take a full dump: %w", err)
	}

	// dump and upload binlog for the second or later backups
	if doBackupBinlog {
		if err := bm.backupBinlog(ctx, op); err != nil {
			// since the full backup has succeeded, we should continue
			ev := event.BackupNoBinlog.ToEvent(bm.clusterRef)
			if err := bm.client.Create(ctx, ev); err != nil {
				bm.log.Error(err, "failed to create an event for no-binlog")
			}
			bm.log.Error(err, "failed to backup binary logs")
			bm.warnings = append(bm.warnings, fmt.Sprintf("failed to backup binary logs: %v", err))
		}
	}

	elapsed := time.Since(bm.startTime)

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cluster := &mocov1beta2.MySQLCluster{}
		if err := bm.client.Get(ctx, client.ObjectKeyFromObject(bm.cluster), cluster); err != nil {
			return err
		}

		sb := &cluster.Status.Backup
		sb.Time = metav1.NewTime(bm.startTime)
		sb.Elapsed = metav1.Duration{Duration: elapsed}
		sb.SourceIndex = sourceIndex
		sb.SourceUUID = bm.status.UUID
		sb.UUIDSet = bm.uuidSet
		sb.BinlogFilename = bm.status.CurrentBinlog
		sb.GTIDSet = bm.gtidSet
		sb.DumpSize = bm.dumpSize
		sb.BinlogSize = bm.binlogSize
		sb.WorkDirUsage = bm.workDirUsage
		sb.Warnings = bm.warnings

		return bm.client.Status().Update(ctx, cluster)
	})
	if err != nil {
		return fmt.Errorf("failed to update MySQLCluster status: %w", err)
	}

	ev := event.BackupCreated.ToEvent(bm.clusterRef)
	if err := bm.client.Create(ctx, ev); err != nil {
		bm.log.Error(err, "failed to create an event for backup creation")
	}
	bm.log.Info("backup finished successfully")

	return nil
}

func (bm *BackupManager) GetUUIDSet(ctx context.Context, pods []*corev1.Pod) (map[string]string, error) {
	cluster := bm.cluster
	uuids := make(map[string]string, len(pods))
	for i := range pods {
		if podIsReady(pods[i]) {
			op, err := newOperator(cluster.PodHostname(i),
				constants.MySQLPort,
				constants.BackupUser,
				bm.mysqlPassword,
				bm.threads)
			if err != nil {
				return nil, fmt.Errorf("failed to create operator: %w", err)
			}
			defer op.Close()

			// A NetworkPolicy may not allow a new Pod to connect right away.
			if err := wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(context.Context) (bool, error) {
				return op.Ping() == nil, nil
			}); err != nil {
				bm.log.Error(err, "failed to connect to mysqld", "index", i)
				continue
			}

			if err := op.GetServerStatus(ctx, &bm.status); err != nil {
				continue
			}
			uuids[strconv.Itoa(i)] = bm.status.UUID
		}
	}
	return uuids, nil
}

// ChoosePod chooses a pod to take a backup from.
// It returns the index of the chosen pod and whether backupBinlog should be called.
func (bm *BackupManager) ChoosePod(ctx context.Context, pods []*corev1.Pod) (int, bool, error) {
	currentPrimaryIndex := bm.cluster.Status.CurrentPrimaryIndex
	lastBackup := &bm.cluster.Status.Backup
	// if this is the first time
	if lastBackup.Time.IsZero() {
		for i := range pods {
			if i == currentPrimaryIndex {
				continue
			}
			if podIsReady(pods[i]) {
				return i, false, nil
			}
		}
		if podIsReady(pods[currentPrimaryIndex]) {
			return currentPrimaryIndex, false, nil
		} else {
			return 0, false, errors.New("no ready pod exists")
		}
	}

	var choosableIndexes []int
	// for backward compatibility
	// if lastBackup.UUIDSet is empty, use lastBackup.SourceUUID
	if len(lastBackup.UUIDSet) == 0 {
		s := map[string]string{strconv.Itoa(lastBackup.SourceIndex): lastBackup.SourceUUID}
		choosableIndexes = getIdxsWithUnchangedUUID(bm.uuidSet, s)
	} else {
		choosableIndexes = getIdxsWithUnchangedUUID(bm.uuidSet, lastBackup.UUIDSet)
	}

	if len(choosableIndexes) == 0 {
		bm.log.Info("the server_uuid of all pods has changed or some pods are not ready")
		bm.warnings = append(bm.warnings, "skip binlog backups because some binlog files may be missing")
		for i := range pods {
			if i == currentPrimaryIndex {
				continue
			}
			if podIsReady(pods[i]) {
				return i, false, nil
			}
		}
		if podIsReady(pods[currentPrimaryIndex]) {
			return currentPrimaryIndex, false, nil
		} else {
			return 0, false, errors.New("no ready pod exists")
		}
	}

	replicas := []int{}
	lastIndex := lastBackup.SourceIndex
	for _, i := range choosableIndexes {
		if i == currentPrimaryIndex {
			continue
		}
		if i == lastIndex {
			return i, true, nil
		}
		replicas = append(replicas, i)
	}
	if len(replicas) != 0 {
		return replicas[0], true, nil
	}
	return currentPrimaryIndex, true, nil
}

func (bm *BackupManager) backupFull(ctx context.Context, op bkop.Operator) error {
	dumpDir := filepath.Join(bm.workDir, "dump")
	if err := os.MkdirAll(dumpDir, 0755); err != nil {
		return fmt.Errorf("failed to make dump directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dumpDir) }()

	if err := op.DumpFull(ctx, dumpDir); err != nil {
		return fmt.Errorf("failed to take a full dump: %w", err)
	}

	gtid, err := bkop.GetGTIDExecuted(dumpDir)
	if err != nil {
		return fmt.Errorf("failed to get GTID set from the dump: %w", err)
	}
	bm.gtidSet = gtid

	usage, err := dirUsage(dumpDir)
	if err != nil {
		return fmt.Errorf("failed to calculate dir usage: %w", err)
	}
	bm.workDirUsage = usage
	bm.log.Info("work dir usage (full dump)", "bytes", usage)

	tarCmd := exec.Command("tar", "-c", "-f", "-", "-C", bm.workDir, "dump")
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("failed to create pipe: %w", err)
	}
	defer func() {
		if pr != nil {
			_ = pr.Close()
		}
		if pw != nil {
			_ = pw.Close()
		}
	}()
	tarCmd.Stdout = pw
	tarCmd.Stderr = os.Stderr

	if err := tarCmd.Start(); err != nil {
		return fmt.Errorf("failed to start tar process: %w", err)
	}
	_ = pw.Close()
	pw = nil

	bw := &ByteCountWriter{}
	key := calcKey(bm.cluster.Namespace, bm.cluster.Name, constants.DumpFilename, bm.startTime)
	if err := bm.bucket.Put(ctx, key, io.TeeReader(pr, bw), usage); err != nil {
		return fmt.Errorf("failed to put dump.tar: %w", err)
	}
	if err := tarCmd.Wait(); err != nil {
		return fmt.Errorf("tar command failed: %w", err)
	}

	bm.dumpSize = bw.Written()
	bm.log.Info("uploaded dump file", "key", key, "bytes", bm.dumpSize)
	return nil
}

func (bm *BackupManager) backupBinlog(ctx context.Context, op bkop.Operator) error {
	binlogDir := filepath.Join(bm.workDir, "binlog")
	if err := os.MkdirAll(binlogDir, 0755); err != nil {
		return fmt.Errorf("failed to make binlog dump directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(binlogDir) }()

	lastBackup := &bm.cluster.Status.Backup
	binlogName := lastBackup.BinlogFilename
	if bm.sourceIndex != lastBackup.SourceIndex {
		binlogs, err := op.GetBinlogs(ctx)
		if err != nil {
			return fmt.Errorf("failed to list binlog files: %w", err)
		}
		if len(binlogs) == 0 {
			return fmt.Errorf("no binlog files found")
		}
		bkop.SortBinlogs(binlogs)
		binlogName = binlogs[0]
	}

	if err := op.DumpBinlog(ctx, binlogDir, binlogName, lastBackup.GTIDSet); err != nil {
		return fmt.Errorf("failed to exec mysqlbinlog command: %w", err)
	}

	usage, err := dirUsage(binlogDir)
	if err != nil {
		return fmt.Errorf("failed to calculate dir usage: %w", err)
	}
	bm.log.Info("work dir usage (binlog)", "bytes", usage)
	if usage > bm.workDirUsage {
		bm.workDirUsage = usage
	}

	tarCmd := exec.Command("tar", "-c", "-f", "-", "-C", bm.workDir, "binlog")
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("failed to create pipe: %w", err)
	}
	defer func() {
		if pr != nil {
			_ = pr.Close()
		}
		if pw != nil {
			_ = pw.Close()
		}
	}()
	tarCmd.Stdout = pw
	tarCmd.Stderr = os.Stderr

	if err := tarCmd.Start(); err != nil {
		return fmt.Errorf("failed to start tar process: %w", err)
	}
	_ = pw.Close()
	pw = nil

	zstdCmd := exec.Command("zstd", "--no-progress", "-T"+fmt.Sprint(bm.threads))
	zstdCmd.Stdin = pr
	pr2, pw2, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("failed to create pipe: %w", err)
	}
	defer func() {
		if pr2 != nil {
			_ = pr2.Close()
		}
		if pw2 != nil {
			_ = pw2.Close()
		}
	}()
	zstdCmd.Stdout = pw2
	zstdCmd.Stderr = os.Stderr

	if err := zstdCmd.Start(); err != nil {
		return fmt.Errorf("failed to start zstd process: %w", err)
	}
	_ = pw2.Close()
	pw2 = nil

	bw := &ByteCountWriter{}
	key := calcKey(bm.cluster.Namespace, bm.cluster.Name, constants.BinlogFilename, lastBackup.Time.Time)
	if err := bm.bucket.Put(ctx, key, io.TeeReader(pr2, bw), usage); err != nil {
		return fmt.Errorf("failed to put binlog.tar.zst: %w", err)
	}
	if err := tarCmd.Wait(); err != nil {
		return fmt.Errorf("tar command failed: %w", err)
	}
	if err := zstdCmd.Wait(); err != nil {
		return fmt.Errorf("zstd command failed: %w", err)
	}

	bm.binlogSize = bw.Written()
	bm.log.Info("uploaded binlog files", "key", key, "bytes", bm.binlogSize)
	return nil
}

func podIsReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type != corev1.PodReady {
			continue
		}
		return cond.Status == corev1.ConditionTrue
	}
	return false
}

func dirUsage(dir string) (int64, error) {
	var usage int64
	fn := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}

		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			usage += info.Size()
		} else {
			usage += st.Blocks * 512
		}
		return nil
	}
	if err := filepath.WalkDir(dir, fn); err != nil {
		return 0, err
	}

	return usage, nil
}

func getIdxsWithUnchangedUUID(current, last map[string]string) []int {
	idxs := []int{}
	for key, currentUUID := range current {
		if lastUUID, ok := last[key]; ok && currentUUID == lastUUID {
			i, err := strconv.Atoi(key)
			if err != nil {
				continue
			}
			idxs = append(idxs, i)
		}
	}
	sort.Ints(idxs)
	return idxs
}
