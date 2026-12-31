package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/bnema/gordon/internal/adapters/dto"
	"github.com/bnema/gordon/pkg/bytesize"
)

// newBackupCmd creates the backup command group. Backups are identified by
// app, service, and the declared database or volume: a domain is never an
// identity.
func newBackupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "backups",
		Aliases: []string{"backup"},
		Short:   "Manage app backups",
		Long: `Manage app backups.

Backup targets come from the app manifest: a service declares its databases
and volumes, and which of them are backed up. Runs locally through the daemon's
authenticated Unix socket, or against a remote Gordon instance when --remote
targeting is configured.`,
	}

	cmd.AddCommand(newBackupListCmd())
	cmd.AddCommand(newBackupRunCmd())
	cmd.AddCommand(newBackupStatusCmd())
	cmd.AddCommand(newBackupVolumeCmd())

	return cmd
}

// newBackupVolumeCmd creates the `backup volume` group.
func newBackupVolumeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "volume",
		Short: "Manage app volume backups",
	}
	cmd.AddCommand(newVolumeBackupListCmd())
	cmd.AddCommand(newVolumeBackupRunCmd())
	cmd.AddCommand(newVolumeBackupStatusCmd())
	return cmd
}

func newBackupListCmd() *cobra.Command {
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   "list [APP]",
		Short: "List database backups",
		Long:  cliRenderMuted("List stored backups for all apps, or for one app."),
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := ""
			if len(args) == 1 {
				app = args[0]
			}
			handle, err := resolveControlPlane(cliConfigPath)
			if err != nil {
				return err
			}
			defer handle.close()
			return runBackupList(cmd.Context(), handle.plane, app, cmd.OutOrStdout(), jsonOut)
		},
	}

	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

func runBackupList(ctx context.Context, plane ControlPlane, app string, out io.Writer, jsonOut bool) error {
	jobs, err := plane.ListBackups(ctx, app)
	if err != nil {
		return fmt.Errorf("failed to list backups: %w", err)
	}
	return printBackupJobs(out, jobs, jsonOut)
}

func printBackupJobs(out io.Writer, jobs []dto.BackupJob, jsonOut bool) error {
	if len(jobs) == 0 {
		if jsonOut {
			return writeJSON(out, []dto.BackupJob{})
		}
		return cliWriteLine(out, cliRenderMuted("No backups found"))
	}

	if jsonOut {
		return writeJSON(out, jobs)
	}

	if err := cliWriteLine(out, cliRenderTitle("Backups")); err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "APP\tSERVICE\tDATABASE\tSTATUS\tSTARTED_AT\tBACKUP_ID"); err != nil {
		return err
	}
	for _, job := range jobs {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			job.App, job.Service, job.Database, job.Status, formatBackupTime(job.StartedAt), job.ID); err != nil {
			return err
		}
	}
	return w.Flush()
}

func newBackupRunCmd() *cobra.Command {
	var service string
	var database string
	var wait bool
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   "run APP",
		Short: "Start a database backup now",
		Long: cliRenderMuted(`Start the declared database backup of one app service.

The backup runs on the server and returns at once; --wait follows it to
the end and fails when the backup fails. Stopping the wait never stops
the backup.

--service and --database select the target. Omitting a selector is only
allowed when exactly one compatible target exists.`),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			handle, err := resolveControlPlane(cliConfigPath)
			if err != nil {
				return err
			}
			defer handle.close()
			return runBackupRun(cmd.Context(), handle.plane, args[0], service, database, wait, cmd.OutOrStdout(), jsonOut)
		},
	}

	cmd.Flags().StringVar(&service, "service", "", "Service that declares the database")
	cmd.Flags().StringVar(&database, "database", "", "Declared database name (optional)")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait until the backup completes or fails")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

func runBackupRun(ctx context.Context, plane ControlPlane, app, service, database string, wait bool, out io.Writer, jsonOut bool) error {
	result, err := plane.StartBackup(ctx, app, service, database)
	if err != nil {
		return fmt.Errorf("failed to start backup: %w", err)
	}
	if result.Backup == nil {
		return fmt.Errorf("backup start returned no backup payload")
	}
	job := *result.Backup
	if wait {
		job, err = waitForBackupRun(ctx, job.ID, job,
			func(j dto.BackupJob) string { return j.Status },
			func(ctx context.Context) (dto.BackupJob, error) {
				next, err := plane.GetBackupRun(ctx, app, job.ID)
				if err != nil {
					return dto.BackupJob{}, err
				}
				return *next, nil
			})
		if err != nil {
			return err
		}
	}
	if err := printBackupRun(out, job, jsonOut); err != nil {
		return err
	}
	if backupRunFailed(job.Status) {
		return backupFailure("backup", job.ID, job.Error, job.Diagnostics)
	}
	return nil
}

func backupFailure(kind, id, message, diagnostics string) error {
	if diagnostics != "" {
		message += "\n" + diagnostics
	}
	lines := strings.Split(fmt.Sprintf("%s %s failed: %s", kind, id, message), "\n")
	for i, line := range lines {
		lines[i] = sanitizeTerminalLine(line)
	}
	return errors.New(strings.Join(lines, "\n"))
}

func printBackupRun(out io.Writer, job dto.BackupJob, jsonOut bool) error {
	if jsonOut {
		return writeJSON(out, dto.BackupRunResponse{Status: job.Status, Backup: &job})
	}
	if err := printBackupJobs(out, []dto.BackupJob{job}, false); err != nil {
		return err
	}
	if backupRunSettled(job.Status) {
		return nil
	}
	return cliWriteLine(out, cliRenderMuted("Backup running on the server. Follow it with: gordon backups status (or run again with --wait)"))
}

func newBackupStatusCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show database backup status",
		Long:  cliRenderMuted("Show stored backups plus declared targets that have no completed backup yet."),
		RunE: func(cmd *cobra.Command, args []string) error {
			handle, err := resolveControlPlane(cliConfigPath)
			if err != nil {
				return err
			}
			defer handle.close()
			return runBackupStatus(cmd.Context(), handle.plane, cmd.OutOrStdout(), jsonOut)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

func runBackupStatus(ctx context.Context, plane ControlPlane, out io.Writer, jsonOut bool) error {
	jobs, err := plane.BackupStatus(ctx)
	if err != nil {
		return fmt.Errorf("failed to get backup status: %w", err)
	}
	return printBackupJobs(out, jobs, jsonOut)
}

func newVolumeBackupListCmd() *cobra.Command {
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   "list [APP]",
		Short: "List volume backups",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := ""
			if len(args) == 1 {
				app = args[0]
			}
			handle, err := resolveControlPlane(cliConfigPath)
			if err != nil {
				return err
			}
			defer handle.close()
			return runVolumeBackupList(cmd.Context(), handle.plane, app, cmd.OutOrStdout(), jsonOut)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

func runVolumeBackupList(ctx context.Context, plane ControlPlane, app string, out io.Writer, jsonOut bool) error {
	jobs, err := plane.ListVolumeBackups(ctx, app)
	if err != nil {
		return fmt.Errorf("failed to list volume backups: %w", err)
	}
	return printVolumeBackupJobs(out, jobs, jsonOut)
}

func newVolumeBackupRunCmd() *cobra.Command {
	var service string
	var volume string
	var wait bool
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   "run APP",
		Short: "Start a volume backup now",
		Long: cliRenderMuted(`Start the declared volume backup of one app service.

The backup runs on the server and returns at once; --wait follows it to
the end and fails when the backup fails. Stopping the wait never stops
the backup.

--service and --volume select the target. Omitting a selector is only
allowed when exactly one compatible target exists.`),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			handle, err := resolveControlPlane(cliConfigPath)
			if err != nil {
				return err
			}
			defer handle.close()
			return runVolumeBackupRun(cmd.Context(), handle.plane, args[0], service, volume, wait, cmd.OutOrStdout(), jsonOut)
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "Service that declares the volume")
	cmd.Flags().StringVar(&volume, "volume", "", "Declared volume name (optional)")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait until the backup completes or fails")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

func runVolumeBackupRun(ctx context.Context, plane ControlPlane, app, service, volume string, wait bool, out io.Writer, jsonOut bool) error {
	result, err := plane.StartVolumeBackup(ctx, app, service, volume)
	if err != nil {
		return fmt.Errorf("failed to start volume backup: %w", err)
	}
	switch len(result.Backups) {
	case 0:
		return fmt.Errorf("volume backup start returned no job (are volume backups enabled on the server?)")
	case 1:
	default:
		return fmt.Errorf("volume backup start returned %d jobs, expected 1", len(result.Backups))
	}
	job := result.Backups[0]
	if wait {
		job, err = waitForBackupRun(ctx, job.ID, job,
			func(j dto.VolumeBackupJob) string { return j.Status },
			func(ctx context.Context) (dto.VolumeBackupJob, error) {
				next, err := plane.GetVolumeBackupRun(ctx, app, job.ID)
				if err != nil {
					return dto.VolumeBackupJob{}, err
				}
				return *next, nil
			})
		if err != nil {
			return err
		}
	}
	if err := printVolumeBackupRun(out, job, jsonOut); err != nil {
		return err
	}
	if backupRunFailed(job.Status) {
		return backupFailure("volume backup", job.ID, job.Error, job.Diagnostics)
	}
	return nil
}

func printVolumeBackupRun(out io.Writer, job dto.VolumeBackupJob, jsonOut bool) error {
	if jsonOut {
		return writeJSON(out, dto.VolumeBackupRunResponse{Status: job.Status, Backups: []dto.VolumeBackupJob{job}})
	}
	if err := printVolumeBackupJobs(out, []dto.VolumeBackupJob{job}, false); err != nil {
		return err
	}
	if backupRunSettled(job.Status) {
		return nil
	}
	return cliWriteLine(out, cliRenderMuted("Volume backup running on the server. Follow it with: gordon backups volume status (or run again with --wait)"))
}

func newVolumeBackupStatusCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show volume backup status",
		RunE: func(cmd *cobra.Command, args []string) error {
			handle, err := resolveControlPlane(cliConfigPath)
			if err != nil {
				return err
			}
			defer handle.close()
			return runVolumeBackupStatus(cmd.Context(), handle.plane, cmd.OutOrStdout(), jsonOut)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

func runVolumeBackupStatus(ctx context.Context, plane ControlPlane, out io.Writer, jsonOut bool) error {
	jobs, err := plane.VolumeBackupStatus(ctx)
	if err != nil {
		return fmt.Errorf("failed to get volume backup status: %w", err)
	}
	return printVolumeBackupJobs(out, jobs, jsonOut)
}

func printVolumeBackupJobs(out io.Writer, jobs []dto.VolumeBackupJob, jsonOut bool) error {
	if len(jobs) == 0 {
		if jsonOut {
			return writeJSON(out, []dto.VolumeBackupJob{})
		}
		return cliWriteLine(out, cliRenderMuted("No volume backups found"))
	}
	if jsonOut {
		return writeJSON(out, jobs)
	}
	if err := cliWriteLine(out, cliRenderTitle("Volume Backups")); err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "APP\tSERVICE\tVOLUME\tCOMPRESSION\tSTATUS\tSTARTED_AT\tSIZE\tARTIFACT"); err != nil {
		return err
	}
	for _, job := range jobs {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			job.App, job.Service, job.VolumeName, job.Compression, job.Status,
			formatBackupTime(job.StartedAt), bytesize.Format(job.SizeBytes), job.ArtifactRef); err != nil {
			return err
		}
	}
	return w.Flush()
}

func formatBackupTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}
