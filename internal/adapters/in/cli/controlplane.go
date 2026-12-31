package cli

import (
	"context"

	"github.com/bnema/gordon/internal/adapters/dto"
	"github.com/bnema/gordon/internal/adapters/in/cli/remote"
	"github.com/bnema/gordon/internal/domain"
)

// ControlPlane defines command operations available to CLI execution paths.
// *remote.Client implements it for both the explicit remote and the
// owner-only local admin socket; tests substitute the generated mock.
type ControlPlane interface {
	// App lifecycle and reads. App mutations are daemon-owned for both
	// the explicit remote and the owner-only local admin socket.
	ApplyApp(ctx context.Context, req dto.AppApplyRequest) (*dto.AppApplyResponse, error)
	ListApps(ctx context.Context) ([]dto.AppSummaryDTO, error)
	ShowApp(ctx context.Context, app string) (*dto.AppShowResponse, error)
	DiffApp(ctx context.Context, app string) (*dto.AppDiffResponse, error)
	DeployApp(ctx context.Context, app string, req dto.AppDeployRequest) (*dto.AppDeployResponse, string, error)
	SetImageApp(ctx context.Context, app string, req dto.AppSetImageRequest) (*dto.AppDeployResponse, string, error)
	StopApp(ctx context.Context, app string) (*dto.AppDeployResponse, string, error)
	StartApp(ctx context.Context, app string) (*dto.AppDeployResponse, string, error)
	RestartApp(ctx context.Context, app, service string, all bool) (*dto.AppDeployResponse, string, error)
	RemoveApp(ctx context.Context, app string) (*dto.AppDeployResponse, string, error)
	OperationByKey(ctx context.Context, app, key string) (*dto.AppDeployResponse, error)
	ListAppSecrets(ctx context.Context, app, service string) ([]dto.AppSecretMetadataDTO, error)
	SetAppSecrets(ctx context.Context, app string, req dto.AppSecretSetRequest) error
	DeleteAppSecret(ctx context.Context, app string, req dto.AppSecretDeleteRequest) error

	GetStatus(ctx context.Context) (*remote.Status, error)
	VerifyAuth(ctx context.Context) (*dto.AuthVerifyResponse, error)
	GetTLSStatus(ctx context.Context) (*dto.TLSStatusResponse, error)
	GetTrafficStatus(ctx context.Context) (*dto.TrafficStatusResponse, error)
	GetCA(ctx context.Context) (*dto.CAResponse, error)
	// Reload returns the changed config keys that need a restart.
	Reload(ctx context.Context) ([]string, error)
	ListNetworks(ctx context.Context) ([]*domain.NetworkInfo, error)
	GetConfig(ctx context.Context) (*remote.Config, error)
	ListTags(ctx context.Context, repository string) ([]string, error)

	ListBackups(ctx context.Context, app string) ([]dto.BackupJob, error)
	BackupStatus(ctx context.Context) ([]dto.BackupJob, error)
	StartBackup(ctx context.Context, app, service, database string) (*dto.BackupRunResponse, error)
	GetBackupRun(ctx context.Context, app, id string) (*dto.BackupJob, error)
	ListVolumeBackups(ctx context.Context, app string) ([]dto.VolumeBackupJob, error)
	VolumeBackupStatus(ctx context.Context) ([]dto.VolumeBackupJob, error)
	StartVolumeBackup(ctx context.Context, app, service, volume string) (*dto.VolumeBackupRunResponse, error)
	GetVolumeBackupRun(ctx context.Context, app, id string) (*dto.VolumeBackupJob, error)

	GetProcessLogs(ctx context.Context, lines int) ([]string, error)
	StreamProcessLogs(ctx context.Context, lines int) (<-chan string, error)

	ListVolumes(ctx context.Context) ([]dto.Volume, error)
	PruneVolumes(ctx context.Context, req dto.VolumePruneRequest) (*dto.VolumePruneResponse, error)
}

var _ ControlPlane = (*remote.Client)(nil)
