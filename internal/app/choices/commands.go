package choices

import (
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

func ResumeQueue(id domain.ThreadID) domain.QueueResumeCommand {
	return domain.QueueResumeCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdQueueResume)}
}

func CancelQueuedRun(id domain.ThreadID, run domain.RunID) domain.QueuedRunCancelCommand {
	return domain.QueuedRunCancelCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdQueuedRunCancel), RunID: run}
}

func StartQueuedRun(id domain.ThreadID, run domain.RunID) domain.QueuedRunStartCommand {
	return domain.QueuedRunStartCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdQueuedRunStart), RunID: run}
}

func MoveQueuedRun(id domain.ThreadID, run domain.RunID, before *domain.RunID) domain.QueuedRunReorderCommand {
	return domain.QueuedRunReorderCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdQueuedRunReorder), RunID: run, BeforeRunID: before}
}

func RenameThread(id domain.ThreadID, title string) domain.ThreadMetadataUpdateCommand {
	return domain.ThreadMetadataUpdateCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadMetadataUpdate), Title: &title}
}

func UpdateTags(id domain.ThreadID, tags []string) domain.ThreadTagsUpdateCommand {
	return domain.ThreadTagsUpdateCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadTagsUpdate), Tags: tags}
}

func SetSettled(id domain.ThreadID, settled bool) domain.ThreadSettleSetCommand {
	return domain.ThreadSettleSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadSettleSet), Settled: settled}
}

func SetAutoSettleDisabled(id domain.ThreadID, disabled bool) domain.ThreadAutoSettleSetCommand {
	return domain.ThreadAutoSettleSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadAutoSettleSet), Disabled: disabled}
}

func Modes(id domain.ThreadID, runtime domain.RuntimeMode, interaction domain.InteractionMode) domain.Command {
	switch {
	case runtime == "":
		return InteractionMode(id, interaction)
	case interaction == "":
		return RuntimeMode(id, runtime)
	default:
		return domain.ThreadModesSetCommand{
			BaseCommand:     domain.NewBaseCommand(id, domain.CmdThreadModesSet),
			RuntimeMode:     runtime,
			InteractionMode: interaction,
		}
	}
}

func RuntimeMode(id domain.ThreadID, mode domain.RuntimeMode) domain.ThreadRuntimeModeSetCommand {
	return domain.ThreadRuntimeModeSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadRuntimeModeSet), RuntimeMode: mode}
}

func InteractionMode(id domain.ThreadID, mode domain.InteractionMode) domain.ThreadInteractionModeSetCommand {
	return domain.ThreadInteractionModeSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadInteractionModeSet), InteractionMode: mode}
}

func SelectModel(id domain.ThreadID, model domain.ModelSelection) domain.ThreadModelSelectionSetCommand {
	return domain.ThreadModelSelectionSetCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadModelSelectionSet), ModelSelection: model}
}

func DeleteThread(id domain.ThreadID) domain.ThreadDeleteCommand {
	return domain.ThreadDeleteCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadDelete)}
}

func DeleteThreadIfUnused(id domain.ThreadID) domain.ThreadDeleteCommand {
	return domain.ThreadDeleteCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadDelete), OnlyIfUnused: true}
}

func SetArchived(id domain.ThreadID, archived bool) domain.Command {
	if archived {
		return domain.ThreadArchiveCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadArchive)}
	}
	return domain.ThreadUnarchiveCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadUnarchive)}
}

func CancelResume(id domain.ThreadID) domain.ThreadResumeCancelCommand {
	return domain.ThreadResumeCancelCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadResumeCancel)}
}

func RestartSession(id domain.ThreadID) domain.Command {
	return domain.ThreadSessionRestartCommand{BaseCommand: domain.NewBaseCommand(id, domain.CmdThreadSessionRestart)}
}

func StopCommand(shell domain.ThreadShell, reason string, force bool) (domain.Command, string, error) {
	switch {
	case force && shell.ActiveRunID == nil:
		return nil, "", fmt.Errorf("thread %s has no running turn to force stop", shell.ID)
	case force:
		return domain.RunForceStopCommand{
			BaseCommand: domain.NewBaseCommand(shell.ID, domain.CmdRunForceStop),
			RunID:       *shell.ActiveRunID,
			Reason:      reason,
		}, "force stopped", nil
	case shell.ActiveRunID != nil:
		return domain.RunInterruptCommand{
			BaseCommand: domain.NewBaseCommand(shell.ID, domain.CmdRunInterrupt),
			RunID:       *shell.ActiveRunID,
			Reason:      reason,
		}, "interrupted", nil
	default:
		return domain.ThreadStopCommand{
			BaseCommand:        domain.NewBaseCommand(shell.ID, domain.CmdThreadStop),
			Reason:             reason,
			StopDelegatedTasks: true,
		}, "stopped", nil
	}
}
