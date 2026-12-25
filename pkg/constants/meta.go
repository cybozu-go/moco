package constants

// label keys and values
const (
	LabelAppInstance  = "app.kubernetes.io/instance"
	LabelAppNamespace = "app.kubernetes.io/instance-namespace"
	LabelAppName      = "app.kubernetes.io/name"
	AppNameMySQL      = "mysql"
	AppNameBackup     = "mysql-backup"
	LabelAppCreatedBy = "app.kubernetes.io/created-by"
	AppCreator        = "moco"

	LabelMocoRole = "moco.cybozu.com/role"
	RolePrimary   = "primary"
	RoleReplica   = "replica"
)

// annotation keys and values
const (
	AnnDemote                = "moco.cybozu.com/demote"
	AnnSecretVersion         = "moco.cybozu.com/secret-version"
	AnnClusteringStopped     = "moco.cybozu.com/clustering-stopped"
	AnnReconciliationStopped = "moco.cybozu.com/reconciliation-stopped"
	AnnForceRollingUpdate    = "moco.cybozu.com/force-rolling-update"
	AnnPreventDelete         = "moco.cybozu.com/prevent-delete"
	// AnnMigrateSemiSyncPlugins makes moco-agent replace the deprecated
	// semi-sync plugins (rpl_semi_sync_master/slave) with
	// rpl_semi_sync_source/replica at startup. Temporary, until moco-agent
	// migrates unconditionally.
	AnnMigrateSemiSyncPlugins = "moco.cybozu.com/migrate-semi-sync-plugins"
)

// MySQLClusterFinalizer is the finalizer specifier for MySQLCluster.
const MySQLClusterFinalizer = "moco.cybozu.com/mysqlcluster"
