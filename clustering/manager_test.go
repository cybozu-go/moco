package clustering

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	mocov1beta2 "github.com/cybozu-go/moco/api/v1beta2"
	"github.com/cybozu-go/moco/pkg/constants"
	"github.com/cybozu-go/moco/pkg/event"
	"github.com/cybozu-go/moco/pkg/metrics"
	"github.com/go-logr/stdr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func testSetupResources(ctx context.Context, replicas int32, sourceSecret string) {
	err := k8sClient.DeleteAllOf(ctx, &mocov1beta2.MySQLCluster{}, client.InNamespace("test"))
	Expect(err).NotTo(HaveOccurred())
	err = k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("test"))
	Expect(err).NotTo(HaveOccurred())
	err = k8sClient.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace("test"))
	Expect(err).NotTo(HaveOccurred())
	err = k8sClient.DeleteAllOf(ctx, &corev1.Event{}, client.InNamespace("test"))
	Expect(err).NotTo(HaveOccurred())

	cluster := &mocov1beta2.MySQLCluster{}
	cluster.Namespace = "test"
	cluster.Name = "test"
	cluster.Spec.Replicas = replicas
	cluster.Spec.ServerIDBase = 10
	cluster.Spec.VolumeClaimTemplates = []mocov1beta2.PersistentVolumeClaim{{}}
	cluster.Spec.PodTemplate.Spec = (mocov1beta2.PodSpecApplyConfiguration)(*corev1ac.PodSpec().WithContainers(
		corev1ac.Container().WithName("mysqld")),
	)
	if sourceSecret != "" {
		cluster.Spec.ReplicationSourceSecretName = &sourceSecret
	}
	err = k8sClient.Create(ctx, cluster)
	Expect(err).NotTo(HaveOccurred())

	for i := 0; i < int(replicas); i++ {
		pod := &corev1.Pod{}
		pod.Namespace = "test"
		pod.Name = cluster.PodName(i)
		pod.Labels = map[string]string{
			constants.LabelAppName:     constants.AppNameMySQL,
			constants.LabelAppInstance: cluster.Name,
		}
		pod.Spec.Containers = []corev1.Container{{Name: "mysqld", Image: "mysql"}}
		err = k8sClient.Create(ctx, pod)
		Expect(err).NotTo(HaveOccurred())
		pod.Status.PodIP = "0.0.0.0"
		err = k8sClient.Status().Update(ctx, pod)
		Expect(err).NotTo(HaveOccurred())
	}

	passwd := mysqlPassword.ToSecret()
	passwd.Namespace = "test"
	passwd.Name = cluster.UserSecretName()
	err = k8sClient.Create(ctx, passwd)
	Expect(err).NotTo(HaveOccurred())
}

func testGetCluster(ctx context.Context) (*mocov1beta2.MySQLCluster, error) {
	c := &mocov1beta2.MySQLCluster{}
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: "test"}, c)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func testGetCondition(cluster *mocov1beta2.MySQLCluster, condType string) (metav1.Condition, error) {
	for _, cond := range cluster.Status.Conditions {
		if cond.Type != condType {
			continue
		}
		return cond, nil
	}
	return metav1.Condition{}, fmt.Errorf("no %s condition", condType)
}

// waitForClusterHealthy waits until the Healthy condition of the cluster
// becomes True and returns the cluster at that point.
func waitForClusterHealthy(ctx context.Context) *mocov1beta2.MySQLCluster {
	GinkgoHelper()
	var cluster *mocov1beta2.MySQLCluster
	Eventually(func(g Gomega) {
		var err error
		cluster, err = testGetCluster(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(condHealthy.Status).To(Equal(metav1.ConditionTrue))
	}).Should(Succeed())
	return cluster
}

var _ = Describe("manager", func() {
	ctx := context.Background()
	var (
		stopFunc func()
		mgr      manager.Manager
		af       *mockAgentFactory
		of       *mockOpFactory
		ms       metricsSet
		cm       ClusterManager
	)
	BeforeEach(func() {
		resetGTIDMap()
		af = &mockAgentFactory{}
		of = newMockOpFactory()

		reg := prometheus.NewRegistry()
		metrics.Register(reg)

		ms.checkCount = metrics.CheckCountVec.WithLabelValues("test", "test")
		ms.errorCount = metrics.ErrorCountVec.WithLabelValues("test", "test")
		ms.available = metrics.AvailableVec.WithLabelValues("test", "test")
		ms.healthy = metrics.HealthyVec.WithLabelValues("test", "test")
		ms.switchoverCount = metrics.SwitchoverCountVec.WithLabelValues("test", "test")
		ms.failoverCount = metrics.FailoverCountVec.WithLabelValues("test", "test")
		ms.replicas = metrics.TotalReplicasVec.WithLabelValues("test", "test")
		ms.readyReplicas = metrics.ReadyReplicasVec.WithLabelValues("test", "test")
		ms.errantReplicas = metrics.ErrantReplicasVec.WithLabelValues("test", "test")
		ms.backupTimestamp = metrics.BackupTimestamp.WithLabelValues("test", "test")
		ms.backupElapsed = metrics.BackupElapsed.WithLabelValues("test", "test")
		ms.backupDumpSize = metrics.BackupDumpSize.WithLabelValues("test", "test")
		ms.backupBinlogSize = metrics.BackupBinlogSize.WithLabelValues("test", "test")
		ms.backupWorkDirUsage = metrics.BackupWorkDirUsage.WithLabelValues("test", "test")
		ms.backupWarnings = metrics.BackupWarnings.WithLabelValues("test", "test")
		ms.systemUserAuthPluginSynced = metrics.SystemUserAuthPluginSyncedVec.WithLabelValues("test", "test")

		var err error
		mgr, err = ctrl.NewManager(cfg, ctrl.Options{
			Scheme:         scheme,
			LeaderElection: false,
			Metrics: metricsserver.Options{
				BindAddress: "0",
			},
		})
		Expect(err).NotTo(HaveOccurred())

		ctx, cancel := context.WithCancel(ctx)
		stopFunc = cancel
		go func() {
			defer GinkgoRecover()
			err := mgr.Start(ctx)
			Expect(err).NotTo(HaveOccurred())
		}()
		time.Sleep(10 * time.Millisecond)

		cm = NewClusterManager(1*time.Second, mgr, of, af, stdr.New(nil))
	})
	JustAfterEach(func() {
		if cm != nil {
			cm.StopAll()
		}

		if CurrentSpecReport().Failed() {
			cluster, err := testGetCluster(ctx)
			if err == nil {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "    ")
				enc.Encode(cluster)
			}
			return
		}

		By("checking connection leaks")
		Eventually(func() bool {
			return af.allClosed()
		}).Should(BeTrue())
		Eventually(func() bool {
			return of.allClosed()
		}).Should(BeTrue())
	})
	AfterEach(func() {
		stopFunc()
		of.Cleanup()
	})

	It("should setup one-instance cluster and clean up metrics when the cluster is deleted", func() {
		testSetupResources(ctx, 1, "")

		cluster, err := testGetCluster(ctx)
		Expect(err).NotTo(HaveOccurred())
		cm.Update(client.ObjectKeyFromObject(cluster), "test")

		cluster = waitForClusterHealthy(ctx)

		// wait for pods' metadata changes
		Eventually(func(g Gomega) {
			pod := &corev1.Pod{}
			err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(0)}, pod)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
		}).Should(Succeed())

		condInitialized, err := testGetCondition(cluster, mocov1beta2.ConditionInitialized)
		Expect(err).NotTo(HaveOccurred())
		Expect(condInitialized.Status).To(Equal(metav1.ConditionTrue))
		condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(condAvailable.Status).To(Equal(metav1.ConditionTrue))

		Expect(cluster.Status.ErrantReplicaList).To(BeEmpty())
		Expect(cluster.Status.ErrantReplicas).To(Equal(0))
		Expect(cluster.Status.SyncedReplicas).To(Equal(1))

		events := &corev1.EventList{}
		err = k8sClient.List(ctx, events, client.InNamespace("test"))
		Expect(err).NotTo(HaveOccurred())
		Expect(events.Items).To(HaveLen(1))
		Expect(events.Items[0].Reason).To(Equal(event.SetWritable.Reason))

		st := of.getInstanceStatus(cluster.PodHostname(0))
		Expect(st).NotTo(BeNil())
		Expect(st.GlobalVariables.ReadOnly).To(BeFalse())

		Expect(ms.checkCount).To(MetricsIs(">", 0))
		Expect(ms.available).To(MetricsIs("==", 1))
		Expect(ms.healthy).To(MetricsIs("==", 1))
		Expect(ms.replicas).To(MetricsIs("==", 1))
		Expect(ms.readyReplicas).To(MetricsIs("==", 1))
		Expect(ms.errantReplicas).To(MetricsIs("==", 0))

		By("set the instance 0 failing")
		of.setFailing(cluster.PodHostname(0), true)

		// wait for cluster's condition changes
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())

			condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))
		}).Should(Succeed())

		// confirm that the role label is not changed
		Consistently(func(g Gomega) {
			pod := &corev1.Pod{}
			err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(0)}, pod)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
		}).Should(Succeed())

		condInitialized, err = testGetCondition(cluster, mocov1beta2.ConditionInitialized)
		Expect(err).NotTo(HaveOccurred())
		Expect(condInitialized.Status).To(Equal(metav1.ConditionTrue))
		condAvailable, err = testGetCondition(cluster, mocov1beta2.ConditionAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(condAvailable.Status).To(Equal(metav1.ConditionFalse))

		By("stopping the manager process")
		cm.Stop(client.ObjectKeyFromObject(cluster))
		time.Sleep(400 * time.Millisecond)
		of.setFailing(cluster.PodHostname(0), false)

		Eventually(func(g Gomega) {
			ch := make(chan prometheus.Metric, 2)
			metrics.ErrantReplicasVec.Collect(ch)
			g.Expect(ch).NotTo(Receive())
		}).Should(Succeed())

		cluster, err = testGetCluster(ctx)
		Expect(err).NotTo(HaveOccurred())
		condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
		Expect(err).NotTo(HaveOccurred())
		Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))
	})

	Describe("system user auth plugin", func() {
		targetPlugin := mocov1beta2.AuthPluginCachingSHA2Password

		var cluster *mocov1beta2.MySQLCluster

		// setupHealthyCluster creates a fresh cluster, waits until the manager
		// reports it Healthy, and returns the cluster and the index of one
		// instance that is not the primary.
		setupHealthyCluster := func(replicas int32, sourceSecret string) (*mocov1beta2.MySQLCluster, int) {
			GinkgoHelper()
			testSetupResources(ctx, replicas, sourceSecret)
			c, err := testGetCluster(ctx)
			Expect(err).NotTo(HaveOccurred())
			cm.Update(client.ObjectKeyFromObject(c), "test")
			c = waitForClusterHealthy(ctx)
			return c, (c.Status.CurrentPrimaryIndex + 1) % int(replicas)
		}

		// setAuthPluginToSpec updates spec.systemUserAuthPlugin; nil clears it.
		setAuthPluginToSpec := func(p *mocov1beta2.SystemUserAuthPlugin) {
			GinkgoHelper()
			c, err := testGetCluster(ctx)
			Expect(err).NotTo(HaveOccurred())
			c.Spec.SystemUserAuthPlugin = p
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			cm.Update(client.ObjectKeyFromObject(c), "test")
		}

		// waitForAuthPluginCondition waits until the SystemUserAuthPluginSynced
		// condition reaches the given status and reason.
		waitForAuthPluginCondition := func(ctx context.Context, status metav1.ConditionStatus, reason string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				c, err := testGetCluster(ctx)
				g.Expect(err).NotTo(HaveOccurred())
				cond, err := testGetCondition(c, mocov1beta2.ConditionSystemUserAuthPluginSynced)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cond.Status).To(Equal(status))
				g.Expect(cond.Reason).To(Equal(reason))
			}).Should(Succeed())
		}

		When("the field is set on a healthy cluster", func() {
			BeforeEach(func() {
				cluster, _ = setupHealthyCluster(3, "")
				// one transient ALTER USER failure, to be retried on a later tick
				of.setFailAlterOnce(cluster.PodHostname(0))
				setAuthPluginToSpec(&targetPlugin)
			})

			It("converges every MOCO user, retrying past a transient failure", func() {
				waitForAuthPluginCondition(ctx, metav1.ConditionTrue, "Synced")
				Expect(ms.systemUserAuthPluginSynced).To(MetricsIs("==", 1))
				expectAllPluginsConverged(of, cluster, targetPlugin.String())

				// both the change and the injected failure surface as events
				events := &corev1.EventList{}
				Expect(k8sClient.List(ctx, events, client.InNamespace("test"))).To(Succeed())
				changedEvents := 0
				failedEvents := 0
				for _, e := range events.Items {
					switch e.Reason {
					case event.AuthPluginChanged.Reason:
						changedEvents++
					case event.AuthPluginChangeFailed.Reason:
						failedEvents++
					}
				}
				Expect(changedEvents).To(BeNumerically(">", 0))
				Expect(failedEvents).To(BeNumerically(">", 0))
			})
		})

		When("the target plugin is not active on the instances", func() {
			BeforeEach(func() {
				cluster, _ = setupHealthyCluster(3, "")
				for i := range 3 {
					of.disablePlugin(cluster.PodHostname(i), targetPlugin.String())
				}
				setAuthPluginToSpec(&targetPlugin)
			})

			It("reports PluginUnavailable and converges after the plugin becomes active again", func() {
				waitForAuthPluginCondition(ctx, metav1.ConditionFalse, "PluginUnavailable")
				Expect(ms.systemUserAuthPluginSynced).To(MetricsIs("==", 0))

				for i := range 3 {
					of.enablePlugin(cluster.PodHostname(i), targetPlugin.String())
				}
				waitForAuthPluginCondition(ctx, metav1.ConditionTrue, "Synced")
				expectAllPluginsConverged(of, cluster, targetPlugin.String())
			})
		})

		When("the plugins are converged", func() {
			var replica int

			BeforeEach(func() {
				cluster, replica = setupHealthyCluster(3, "")
				setAuthPluginToSpec(&targetPlugin)
				waitForAuthPluginCondition(ctx, metav1.ConditionTrue, "Synced")
			})

			It("reports Unknown while an instance is unreachable and recovers", func() {
				of.setFailing(cluster.PodHostname(replica), true)
				waitForAuthPluginCondition(ctx, metav1.ConditionUnknown, "InstanceUnreachable")
				of.setFailing(cluster.PodHostname(replica), false)
				waitForAuthPluginCondition(ctx, metav1.ConditionTrue, "Synced")
			})

			It("restores super_read_only left lowered by a crashed convergence", func() {
				of.setSuperReadOnly(cluster.PodHostname(replica), false)
				Eventually(func(g Gomega) {
					st := of.getInstanceStatus(cluster.PodHostname(replica))
					g.Expect(st.GlobalVariables.SuperReadOnly).To(BeTrue())
					c, err := testGetCluster(ctx)
					g.Expect(err).NotTo(HaveOccurred())
					condHealthy, err := testGetCondition(c, mocov1beta2.ConditionHealthy)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(condHealthy.Status).To(Equal(metav1.ConditionTrue))
				}).Should(Succeed())
			})

			It("removes the condition and resets the metric when the field is cleared", func() {
				setAuthPluginToSpec(nil)
				Eventually(func(g Gomega) {
					c, err := testGetCluster(ctx)
					g.Expect(err).NotTo(HaveOccurred())
					_, err = testGetCondition(c, mocov1beta2.ConditionSystemUserAuthPluginSynced)
					g.Expect(err).To(HaveOccurred())
				}).Should(Succeed())
				Expect(ms.systemUserAuthPluginSynced).To(MetricsIsNaN())
			})
		})

		When("the cluster replicates from an external source", func() {
			BeforeEach(func() {
				testSetupResources(ctx, 1, "source")

				sourceSecret := &corev1.Secret{}
				sourceSecret.Namespace = "test"
				sourceSecret.Name = "source"
				sourceSecret.Data = map[string][]byte{
					constants.CloneSourceHostKey:         []byte("external"),
					constants.CloneSourcePortKey:         []byte("3306"),
					constants.CloneSourceUserKey:         []byte("external-donor"),
					constants.CloneSourcePasswordKey:     []byte("p1"),
					constants.CloneSourceInitUserKey:     []byte("external-init"),
					constants.CloneSourceInitPasswordKey: []byte("init"),
				}
				Expect(k8sClient.Create(ctx, sourceSecret)).To(Succeed())

				c, err := testGetCluster(ctx)
				Expect(err).NotTo(HaveOccurred())
				cm.Update(client.ObjectKeyFromObject(c), "test")
				cluster = waitForClusterHealthy(ctx)
				setAuthPluginToSpec(&targetPlugin)
			})

			It("temporarily disables super_read_only on the intermediate primary and re-enables it after updating the auth plugin", func() {
				waitForAuthPluginCondition(ctx, metav1.ConditionTrue, "Synced")
				expectAllPluginsConverged(of, cluster, targetPlugin.String())
				st := of.getInstanceStatus(cluster.PodHostname(0))
				Expect(st).NotTo(BeNil())
				Expect(st.GlobalVariables.SuperReadOnly).To(BeTrue())
			})
		})
	})

	It("should manage an intermediate primary, switchover, and scaling out the cluster", func() {
		testSetupResources(ctx, 1, "source")

		cluster, err := testGetCluster(ctx)
		Expect(err).NotTo(HaveOccurred())
		cm.Update(client.ObjectKeyFromObject(cluster), "test")
		defer func() {
			cm.Stop(client.ObjectKeyFromObject(cluster))
			time.Sleep(400 * time.Millisecond)
			Eventually(func(g Gomega) {
				ch := make(chan prometheus.Metric, 2)
				metrics.ErrantReplicasVec.Collect(ch)
				g.Expect(ch).NotTo(Receive())
			}).Should(Succeed())
		}()

		By("checking cloning status")
		// wait for cluster's condition changes
		// at this time, the clone cannot be started because source secret does not exist.
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())

			condInitialized, err := testGetCondition(cluster, mocov1beta2.ConditionInitialized)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condInitialized.Reason).To(Equal(StateCloning.String()))
		}).Should(Succeed())

		// confirm that the manager continues to try to clone
		Consistently(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.Cloned).To(BeFalse())

			condInitialized, err := testGetCondition(cluster, mocov1beta2.ConditionInitialized)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condInitialized.Reason).To(Equal(StateCloning.String()))
		}, 3).Should(Succeed())

		// role label should not be set because the initialization of primary is not finished
		Consistently(func(g Gomega) {
			pod := &corev1.Pod{}
			err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(0)}, pod)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.Labels).NotTo(HaveKey(constants.LabelMocoRole))
		}).Should(Succeed())

		condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(condAvailable.Status).To(Equal(metav1.ConditionFalse))
		condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
		Expect(err).NotTo(HaveOccurred())
		Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))

		Expect(ms.checkCount).To(MetricsIs(">", 0))
		Expect(ms.errorCount).To(MetricsIs(">", 0))
		Expect(ms.available).To(MetricsIs("==", 0))
		Expect(ms.healthy).To(MetricsIs("==", 0))
		Expect(ms.replicas).To(MetricsIs("==", 1))
		Expect(ms.readyReplicas).To(MetricsIs("==", 0))

		By("creating source secret")
		sourceSecret := &corev1.Secret{}
		sourceSecret.Namespace = "test"
		sourceSecret.Name = "source"
		sourceSecret.Data = map[string][]byte{
			constants.CloneSourceHostKey:         []byte("external"),
			constants.CloneSourcePortKey:         []byte("3306"),
			constants.CloneSourceUserKey:         []byte("external-donor"),
			constants.CloneSourcePasswordKey:     []byte("p1"),
			constants.CloneSourceInitUserKey:     []byte("external-init"),
			constants.CloneSourceInitPasswordKey: []byte("init"),
		}
		err = k8sClient.Create(ctx, sourceSecret)
		Expect(err).NotTo(HaveOccurred())

		By("checking the cluster to become healthy")
		cluster = waitForClusterHealthy(ctx)

		Expect(cluster.Status.Cloned).To(BeTrue())

		events := &corev1.EventList{}
		err = k8sClient.List(ctx, events, client.InNamespace("test"))
		Expect(err).NotTo(HaveOccurred())
		Expect(events.Items).NotTo(BeEmpty())
		var cloneErrors, cloneSuccesses, otherEvents int
		for _, ev := range events.Items {
			switch ev.Reason {
			case event.InitCloneSucceeded.Reason:
				cloneSuccesses++
			case event.InitCloneFailed.Reason:
				cloneErrors++
			default:
				otherEvents++
			}
		}
		Expect(cloneErrors).To(BeNumerically(">", 0))
		Expect(cloneSuccesses).To(Equal(1))
		Expect(otherEvents).To(Equal(0))

		By("scaling out the cluster from 1 to 3 instances")
		of.resetKillConnectionsCount()
		cluster.Spec.Replicas = 3
		err = k8sClient.Update(ctx, cluster)
		Expect(err).NotTo(HaveOccurred())

		for i := 1; i < 3; i++ {
			pod := &corev1.Pod{}
			pod.Namespace = "test"
			pod.Name = cluster.PodName(i)
			pod.Labels = map[string]string{
				constants.LabelAppName:     constants.AppNameMySQL,
				constants.LabelAppInstance: cluster.Name,
			}
			pod.Spec.Containers = []corev1.Container{{Name: "mysqld", Image: "mysql"}}
			err = k8sClient.Create(ctx, pod)
			Expect(err).NotTo(HaveOccurred())
			pod.Status.PodIP = "0.0.0.0"
			err = k8sClient.Status().Update(ctx, pod)
			Expect(err).NotTo(HaveOccurred())
		}

		// wait for cluster's condition changes
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.SyncedReplicas).To(Equal(3), "status is not updated yet")

			condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condHealthy.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 3 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		Expect(ms.available).To(MetricsIs("==", 1))
		Expect(ms.healthy).To(MetricsIs("==", 1))
		Expect(ms.replicas).To(MetricsIs("==", 3))
		Expect(ms.readyReplicas).To(MetricsIs("==", 3))

		st0 := of.getInstanceStatus(cluster.PodHostname(0))
		Expect(st0).NotTo(BeNil())
		Expect(st0.GlobalVariables.SuperReadOnly).To(BeTrue())
		Expect(st0.GlobalVariables.SemiSyncSourceEnabled).To(BeFalse())
		for i := 1; i < 3; i++ {
			st := of.getInstanceStatus(cluster.PodHostname(1))
			Expect(st.GlobalVariables.SuperReadOnly).To(BeTrue())
			Expect(st.GlobalVariables.SemiSyncReplicaEnabled).To(BeFalse())
			Expect(st.ReplicaStatus).NotTo(BeNil())
			Expect(st.ReplicaStatus.ReplicaIORunning).To(Equal("Yes"))
		}

		Expect(of.getKillConnectionsCount(cluster.PodHostname(0))).To(Equal(0)) // connection should not be killed

		By("doing a switchover")
		of.resetKillConnectionsCount()
		// advance the executed GTID set on the source and the primary
		testSetGTID("external", "ex:1,ex:2,ex:3,ex:4,ex:5")
		testSetGTID(cluster.PodHostname(0), "ex:1,ex:2,ex:3,ex:4,ex:5")

		pod0 := &corev1.Pod{}
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(0)}, pod0)
		Expect(err).NotTo(HaveOccurred())
		pod0.Annotations = map[string]string{constants.AnnDemote: "true"}
		err = k8sClient.Update(ctx, pod0)
		Expect(err).NotTo(HaveOccurred())

		// wait for the new primary to be selected
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.CurrentPrimaryIndex).NotTo(Equal(0), "the primary is not switched yet")
		}).Should(Succeed())

		newPrimary := cluster.Status.CurrentPrimaryIndex

		// check that MOCO waited for the GTID
		gtidNew, _ := testGetGTID(cluster.PodHostname(newPrimary))
		Expect(gtidNew).To(Equal("ex:1,ex:2,ex:3,ex:4,ex:5"))

		Eventually(func(g Gomega) {
			st := of.getInstanceStatus(cluster.PodHostname(newPrimary))
			g.Expect(st).NotTo(BeNil())
			g.Expect(st.ReplicaHosts).To(HaveLen(2))
		}).Should(Succeed())

		events = &corev1.EventList{}
		err = k8sClient.List(ctx, events, client.InNamespace("test"))
		Expect(err).NotTo(HaveOccurred())
		var switchOverEvents, cloneEvents int
		for _, ev := range events.Items {
			switch ev.Reason {
			case event.CloneSucceeded.Reason:
				cloneEvents++
			case event.SwitchOverSucceeded.Reason:
				switchOverEvents++
			}
		}
		Expect(cloneEvents).To(Equal(2))
		Expect(switchOverEvents).To(Equal(1))

		cluster = waitForClusterHealthy(ctx)

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 3 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case newPrimary:
					g.Expect(pod.Annotations).NotTo(HaveKey(constants.AnnDemote))
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				default:
					g.Expect(pod.Annotations).NotTo(HaveKey(constants.AnnDemote))
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		Expect(cluster.Status.SyncedReplicas).To(Equal(3))
		Expect(ms.available).To(MetricsIs("==", 1))
		Expect(ms.healthy).To(MetricsIs("==", 1))
		Expect(ms.replicas).To(MetricsIs("==", 3))
		Expect(ms.readyReplicas).To(MetricsIs("==", 3))
		Expect(ms.errantReplicas).To(MetricsIs("==", 0))
		Expect(ms.switchoverCount).To(MetricsIs("==", 1))
		Expect(ms.failoverCount).To(MetricsIs("==", 0))

		for i := range 3 {
			st := of.getInstanceStatus(cluster.PodHostname(i))
			Expect(st).NotTo(BeNil())
			Expect(st.GlobalVariables.SuperReadOnly).To(BeTrue())
			Expect(st.GlobalVariables.SemiSyncReplicaEnabled).To(BeFalse())
			Expect(st.ReplicaStatus).NotTo(BeNil())
			if i == newPrimary {
				Expect(st.ReplicaStatus.SourceHost).To(Equal("external"))
			} else {
				Expect(st.ReplicaStatus.SourceHost).To(Equal(cluster.PodHostname(newPrimary)))
			}
		}

		// confirm that connections of the mysql whose role has changed are killed
		for i := range 3 {
			switch i {
			case 0: // KilleConnection is called twice: when the start of the switchover and the changing of role.
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(2))
			case newPrimary:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(1))
			default:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(0))
			}
		}

		By("stopping replication from external mysqld")
		// advance the source GTID beforehand
		testSetGTID("external", "ex:1,ex:2,ex:3,ex:4,ex:5,ex:6")

		cluster.Spec.ReplicationSourceSecretName = nil
		err = k8sClient.Update(ctx, cluster)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			st := of.getInstanceStatus(cluster.PodHostname(newPrimary))
			g.Expect(st).NotTo(BeNil())
			g.Expect(st.GlobalVariables.ReadOnly).To(BeFalse(), "the primary is still read-only")
		}).Should(Succeed())

		// pods' metadata should not be changed
		Consistently(func(g Gomega) {
			for i := range 3 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case newPrimary:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		for i := range 3 {
			st := of.getInstanceStatus(cluster.PodHostname(i))
			Expect(st).NotTo(BeNil())
			switch i {
			case newPrimary:
				Expect(st.GlobalVariables.ReadOnly).To(BeFalse())
				Expect(st.GlobalVariables.SemiSyncSourceEnabled).To(BeTrue())
				Expect(st.ReplicaStatus).To(BeNil())
				Expect(st.ReplicaHosts).To(HaveLen(2))
			default:
				Expect(st.GlobalVariables.SuperReadOnly).To(BeTrue())
				Expect(st.GlobalVariables.SemiSyncReplicaEnabled).To(BeTrue())
				Expect(st.ReplicaStatus).NotTo(BeNil())
				Expect(st.ReplicaStatus.SourceHost).To(Equal(cluster.PodHostname(newPrimary)))
			}
		}
	})

	It("should handle failover", func() {
		testSetupResources(ctx, 3, "")

		cluster, err := testGetCluster(ctx)
		Expect(err).NotTo(HaveOccurred())
		cm.Update(client.ObjectKeyFromObject(cluster), "test")
		defer func() {
			cm.Stop(client.ObjectKeyFromObject(cluster))
			time.Sleep(400 * time.Millisecond)
			Eventually(func(g Gomega) {
				ch := make(chan prometheus.Metric, 2)
				metrics.ErrantReplicasVec.Collect(ch)
				g.Expect(ch).NotTo(Receive())
			}).Should(Succeed())
		}()

		cluster = waitForClusterHealthy(ctx)

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 3 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		By("triggering a failover")
		of.resetKillConnectionsCount()
		testSetGTID(cluster.PodHostname(0), "p0:1,p0:2,p0:3") // primary
		testSetGTID(cluster.PodHostname(1), "p0:1")           // new primary
		testSetGTID(cluster.PodHostname(2), "p0:1,p0:2,p0:3")
		of.setRetrievedGTIDSet(cluster.PodHostname(1), "p0:1,p0:2,p0:3")
		of.setRetrievedGTIDSet(cluster.PodHostname(2), "p0:1,p0:2,p0:3")
		of.setFailing(cluster.PodHostname(0), true)

		// wait for the new primary to be selected
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.CurrentPrimaryIndex).To(Equal(1), "the primary is not switched yet")

			condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condAvailable.Status).To(Equal(metav1.ConditionTrue))
			condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))
		}).Should(Succeed())

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 3 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels).NotTo(HaveKey(constants.LabelMocoRole), "failing pod should not have role label")
				case 1:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary), "new primary should have role=primary")
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica), "other replicas should have role=replica")
				}
			}
		}).Should(Succeed())

		st1 := of.getInstanceStatus(cluster.PodHostname(1))
		Expect(st1.GlobalVariables.ExecutedGTID).To(Equal("p0:1,p0:2,p0:3")) // confirm that MOCO waited fot the retrieved GTID set to be executed
		Expect(st1.GlobalVariables.ReadOnly).To(BeFalse())

		Expect(cluster.Status.ErrantReplicas).To(Equal(0))
		Expect(cluster.Status.ErrantReplicaList).To(BeEmpty())

		Expect(ms.available).To(MetricsIs("==", 1))
		Expect(ms.healthy).To(MetricsIs("==", 0))
		Expect(ms.replicas).To(MetricsIs("==", 3))
		Expect(ms.errantReplicas).To(MetricsIs("==", 0))
		Expect(ms.switchoverCount).To(MetricsIs("==", 0))
		Expect(ms.failoverCount).To(MetricsIs("==", 1))

		events := &corev1.EventList{}
		err = k8sClient.List(ctx, events, client.InNamespace("test"))
		Expect(err).NotTo(HaveOccurred())
		var failOverEvents int
		for _, ev := range events.Items {
			switch ev.Reason {
			case event.FailOverSucceeded.Reason:
				failOverEvents++
			}
		}
		Expect(failOverEvents).To(Equal(1))

		for i := range 3 {
			switch i {
			case 1:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(1))
			default:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(0))
			}
		}

		By("recovering failed instance")
		of.resetKillConnectionsCount()
		of.setFailing(cluster.PodHostname(0), false)

		// wait for cluster's condition changes
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.CurrentPrimaryIndex).To(Equal(1), "the primary should not be switched")

			condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condAvailable.Status).To(Equal(metav1.ConditionTrue))
			condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condHealthy.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())

		// confirm the pods' metadata are not updated
		Consistently(func(g Gomega) {
			for i := range 3 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 1:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		for i := range 3 {
			switch i {
			case 0:
				// Any positive kill connection count is acceptable for the primary pod.
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(BeNumerically(">", 0))
			default:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(0))
			}
		}
	})

	It("should handle errant replicas and lost", func() {
		testSetupResources(ctx, 5, "")

		cluster, err := testGetCluster(ctx)
		Expect(err).NotTo(HaveOccurred())
		cm.Update(client.ObjectKeyFromObject(cluster), "test")
		defer func() {
			cm.Stop(client.ObjectKeyFromObject(cluster))
			time.Sleep(400 * time.Millisecond)
			Eventually(func(g Gomega) {
				ch := make(chan prometheus.Metric, 2)
				metrics.ErrantReplicasVec.Collect(ch)
				g.Expect(ch).NotTo(Receive())
			}).Should(Succeed())
		}()

		cluster = waitForClusterHealthy(ctx)

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 5 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		By("making an errant replica")
		of.resetKillConnectionsCount()

		// When the primary load is high, sometimes the gtid_executed of a replica precedes the primary.
		// pod(4) is intended for such situations.
		testSetGTID(cluster.PodHostname(0), "p0:1,p0:2,p0:3") // primary
		testSetGTID(cluster.PodHostname(1), "p0:1,p0:2,p1:1") // errant replica
		testSetGTID(cluster.PodHostname(2), "p0:1")
		testSetGTID(cluster.PodHostname(3), "p0:1,p0:2,p0:3")
		testSetGTID(cluster.PodHostname(4), "p0:1,p0:2,p0:3")

		// wait for the errant replica is detected
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.ErrantReplicas).To(Equal(1))
			g.Expect(cluster.Status.ErrantReplicaList).To(Equal([]int{1}))
		}).Should(Succeed())

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 5 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary))
				case 1:
					g.Expect(pod.Labels).NotTo(HaveKey(constants.LabelMocoRole))
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica))
				}
			}
		}).Should(Succeed())

		condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(condAvailable.Status).To(Equal(metav1.ConditionTrue))
		condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
		Expect(err).NotTo(HaveOccurred())
		Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))

		Expect(ms.available).To(MetricsIs("==", 1))
		Expect(ms.healthy).To(MetricsIs("==", 0))
		Expect(ms.errantReplicas).To(MetricsIs("==", 1))

		st1 := of.getInstanceStatus(cluster.PodHostname(1))
		Expect(st1).NotTo(BeNil())
		if st1.ReplicaHosts != nil {
			Expect(st1.ReplicaStatus.ReplicaIORunning).NotTo(Equal("Yes"))
		}

		for i := range 5 {
			Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(0))
		}

		By("triggering a failover")
		of.setRetrievedGTIDSet(cluster.PodHostname(2), "p0:1")
		of.setRetrievedGTIDSet(cluster.PodHostname(3), "p0:1,p0:2,p0:3")
		of.setRetrievedGTIDSet(cluster.PodHostname(4), "p0:1,p0:2,p0:3")
		of.setFailing(cluster.PodHostname(0), true)

		// wait for the new primary to be selected
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.CurrentPrimaryIndex).To(Equal(3), "the primary is not switched yet")

			condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condAvailable.Status).To(Equal(metav1.ConditionTrue))
			condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))
		}).Should(Succeed())

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 5 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels).NotTo(HaveKey(constants.LabelMocoRole), "failing pod should not have role label")
				case 1:
					g.Expect(pod.Labels).NotTo(HaveKey(constants.LabelMocoRole), "errant pod should not have role label")
				case 3:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary), "new primary should have role=primary")
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica), "other pods should have role=replica")
				}
			}
		}).Should(Succeed())

		st3 := of.getInstanceStatus(cluster.PodHostname(3))
		Expect(st3.GlobalVariables.ReadOnly).To(BeFalse())

		Expect(cluster.Status.ErrantReplicas).To(Equal(1))
		Expect(cluster.Status.ErrantReplicaList).To(Equal([]int{1}))

		Expect(ms.available).To(MetricsIs("==", 1))
		Expect(ms.healthy).To(MetricsIs("==", 0))
		Expect(ms.replicas).To(MetricsIs("==", 5))
		Expect(ms.errantReplicas).To(MetricsIs("==", 1))
		Expect(ms.switchoverCount).To(MetricsIs("==", 0))
		Expect(ms.failoverCount).To(MetricsIs("==", 1))

		events := &corev1.EventList{}
		err = k8sClient.List(ctx, events, client.InNamespace("test"))
		Expect(err).NotTo(HaveOccurred())
		var failOverEvents int
		for _, ev := range events.Items {
			switch ev.Reason {
			case event.FailOverSucceeded.Reason:
				failOverEvents++
			}
		}
		Expect(failOverEvents).To(Equal(1))

		By("re-initializing the errant replica")
		of.resetKillConnectionsCount()
		testSetGTID(cluster.PodHostname(1), "")
		Eventually(func() any {
			return ms.errantReplicas
		}).Should(MetricsIs("==", 0))

		// wait for cluster's condition changes
		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cluster.Status.ErrantReplicas).To(Equal(0))
			g.Expect(cluster.Status.ErrantReplicaList).To(BeEmpty())
		}).Should(Succeed())

		// wait for the pods' metadata are updated
		Eventually(func(g Gomega) {
			for i := range 5 {
				pod := &corev1.Pod{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(i)}, pod)
				g.Expect(err).NotTo(HaveOccurred())
				switch i {
				case 0:
					g.Expect(pod.Labels).NotTo(HaveKey(constants.LabelMocoRole), "failing pod should not have role label")
				case 3:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RolePrimary), "primary pod should have role=primary")
				default:
					g.Expect(pod.Labels[constants.LabelMocoRole]).To(Equal(constants.RoleReplica), "other pods should have role=replica")
				}
			}
		}).Should(Succeed())

		for i := range 5 {
			switch i {
			case 1:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(1))
			default:
				Expect(of.getKillConnectionsCount(cluster.PodHostname(i))).To(Equal(0))
			}
		}

		By("stopping instances to make the cluster lost")
		of.setFailing(cluster.PodHostname(3), true)
		of.setFailing(cluster.PodHostname(1), true)

		Eventually(func(g Gomega) {
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())

			condAvailable, err := testGetCondition(cluster, mocov1beta2.ConditionAvailable)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condAvailable.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condAvailable.Reason).To(Equal(StateLost.String()))
			condHealthy, err := testGetCondition(cluster, mocov1beta2.ConditionHealthy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(condHealthy.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condHealthy.Reason).To(Equal(StateLost.String()))
		}).Should(Succeed())
	})

	It("should export backup related metrics", func() {
		testSetupResources(ctx, 1, "")

		var cluster *mocov1beta2.MySQLCluster
		Eventually(func(g Gomega) {
			var err error
			cluster, err = testGetCluster(ctx)
			g.Expect(err).NotTo(HaveOccurred())

			cluster.Status.Backup.Time = metav1.Now()
			cluster.Status.Backup.Elapsed = metav1.Duration{Duration: time.Minute}
			cluster.Status.Backup.DumpSize = 10
			cluster.Status.Backup.BinlogSize = 20
			cluster.Status.Backup.WorkDirUsage = 30
			cluster.Status.Backup.Warnings = []string{"aaa", "bbb"}
			g.Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
		}).Should(Succeed())

		cm.Update(client.ObjectKeyFromObject(cluster), "test")

		Eventually(func() any {
			return ms.backupTimestamp
		}).ShouldNot(MetricsIs("==", 0))
		time.Sleep(10 * time.Millisecond)
		Expect(ms.backupElapsed).To(MetricsIs("==", 60))
		Expect(ms.backupDumpSize).To(MetricsIs("==", 10))
		Expect(ms.backupBinlogSize).To(MetricsIs("==", 20))
		Expect(ms.backupWorkDirUsage).To(MetricsIs("==", 30))
		Expect(ms.backupWarnings).To(MetricsIs("==", 2))
	})

	It("should detect replication delay and prevent deletion of primary", func() {
		testSetupResources(ctx, 3, "")

		cluster, err := testGetCluster(ctx)
		Expect(err).NotTo(HaveOccurred())
		cm.Update(client.ObjectKeyFromObject(cluster), "test")
		defer func() {
			cm.Stop(client.ObjectKeyFromObject(cluster))
			time.Sleep(400 * time.Millisecond)
			Eventually(func(g Gomega) {
				ch := make(chan prometheus.Metric, 2)
				metrics.ErrantReplicasVec.Collect(ch)
				g.Expect(ch).NotTo(Receive())
			}).Should(Succeed())
		}()

		// set MaxDelaySecondsForPodDeletion to 10sec
		cluster.Spec.MaxDelaySecondsForPodDeletion = 10
		err = k8sClient.Update(ctx, cluster)
		Expect(err).NotTo(HaveOccurred())

		cluster = waitForClusterHealthy(ctx)

		// set replication delay to 100sec
		primary := cluster.Status.CurrentPrimaryIndex
		for i := range 3 {
			if i == primary {
				continue
			}
			of.setSecondsBehindSource(cluster.PodHostname(i), 100)
		}

		// wait for the pods' annotations are updated
		Eventually(func(g Gomega) {
			pod := &corev1.Pod{}
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(primary)}, pod)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.Annotations).To(HaveKeyWithValue(constants.AnnPreventDelete, "true"))
		}).Should(Succeed())

		// set replication delay to 0sec
		for i := range 3 {
			if i == primary {
				continue
			}
			of.setSecondsBehindSource(cluster.PodHostname(i), 0)
		}

		// wait for the pods' annotations are updated
		Eventually(func(g Gomega) {
			pod := &corev1.Pod{}
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "test", Name: cluster.PodName(primary)}, pod)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.Annotations).NotTo(HaveKey(constants.AnnPreventDelete))
		}).Should(Succeed())
	})
})
