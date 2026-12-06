// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"fmt"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// FileTimeout is how long a server has to list a directory or read a file. It is
// a person waiting on a click.
const FileTimeout = 30 * time.Second

// ListFiles asks the agent what a directory holds: the names that hold match, if
// it isn't empty, from the page a token names, if it isn't empty.
func (s *Session) ListFiles(ctx context.Context, path, match, page string) (*agentv1.ListFilesResult, error) {
	call := &agentv1.ListFilesCall{Path: path, Match: match, Page: page}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ListFiles{ListFiles: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetListFiles(); out.GetListing() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a listing with neither what it found nor a refusal", s.name)
}

// ReadFile asks the agent for a file's text.
func (s *Session) ReadFile(ctx context.Context, path string) (*agentv1.ReadFileResult, error) {
	return s.ReadFileWithOptions(ctx, path, false)
}

// ReadFileWithOptions asks the agent for a file's text, or capped binary bytes
// when allowBinary is set (for image previews without a download).
func (s *Session) ReadFileWithOptions(ctx context.Context, path string, allowBinary bool) (*agentv1.ReadFileResult, error) {
	call := &agentv1.ReadFileCall{Path: path, AllowBinary: allowBinary}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ReadFile{ReadFile: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetReadFile(); out.GetFile() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a read with neither the file nor a refusal", s.name)
}

// GuardsWaysIn reports an agent that asks for a passkey before saving what can let
// someone back onto its server. Only it can tell where a path leads, so one that
// doesn't can't be saved through.
func (s *Session) GuardsWaysIn() bool { return s.guardsWaysIn }

// SaveFile asks the agent to replace a file's text, if it is still the version
// read. A stream that drops as it does can leave it either way, which lost says.
// record is what to call the save if it ends once nobody is waiting (OnSaveEnded),
// and confirmed the path a passkey confirmed, if any.
func (s *Session) SaveFile(ctx context.Context, path, content, version, record, confirmed string) (*agentv1.SaveFileResult, error) {
	call := &agentv1.SaveFileCall{Path: path, Content: content, Version: version, Record: record, ConfirmedPath: confirmed}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_SaveFile{SaveFile: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetSaveFile(); out.GetSaved() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a save with neither the file nor a refusal", s.name)
}

// PagesListings reports an agent whose listing goes in name order a page at a time,
// and takes a name to match.
func (s *Session) PagesListings() bool { return s.pagesListings }

// ManagesFiles reports an agent that makes, moves, deletes and puts back files, each
// with the care ADR 0045 says, a passkey for a way in among it.
func (s *Session) ManagesFiles() bool { return s.managesFiles }

// ArchivesFiles reports an agent that compresses and extracts archives on disk,
// and downloads several selected paths as one zip archive.
func (s *Session) ArchivesFiles() bool { return s.archivesFiles }

// FirstPasswords reports an agent that changes a database's first user's password in
// the database as its service restarts with a new one (ADR 0038).
func (s *Session) FirstPasswords() bool { return s.firstPasswords }

// ClickHouseBackups reports an agent that can take and restore native ClickHouse backups.
func (s *Session) ClickHouseBackups() bool { return s.clickHouseBackups }

// Links says whether the agent joins a database shared with an app to the app's link
// network in place, and again as it makes the database's container anew (ADR 0084).
func (s *Session) Links() bool { return s.links }

// VolumeMoves says the agent makes a volume with another's data, as moving an app to
// another project asks (ADR 0084, #572).
func (s *Session) VolumeMoves() bool { return s.volumeMoves }

// SFTPBackups reports whether this agent can use a pinned SFTP backup destination.
func (s *Session) SFTPBackups() bool { return s.sftpBackups }

// BackupSealVersion is the latest sealed archive format the agent claims to read.
func (s *Session) BackupSealVersion() uint32 { return s.backupSealVersion }

// OneDatabaseBackups says the agent backs up one database alone, and says so in what
// it reports (ADR 0084).
func (s *Session) OneDatabaseBackups() bool { return s.oneDatabaseBackups }

// Name is the server's name as this session opened.
func (s *Session) Name() string { return s.name.String() }

// Version is the agent version reported in Hello, or empty if unset.
func (s *Session) Version() string { return s.version }

// MakeFile asks the agent to make an empty file or a folder. confirmed is the path a
// passkey confirmed, if any.
func (s *Session) MakeFile(ctx context.Context, path string, kind dockwellv1.FileType, confirmed, owner string) (*agentv1.MakeFileResult, error) {
	call := &agentv1.Call{Call: &agentv1.Call_MakeFile{MakeFile: &agentv1.MakeFileCall{Path: path, Type: kind, ConfirmedPath: confirmed}}}
	if owner != "" {
		call.Call = &agentv1.Call_MakeOwnedFolder{MakeOwnedFolder: &agentv1.MakeOwnedFolderCall{
			Path: path, Owner: owner, ConfirmedPath: confirmed,
		}}
	}
	r, err := s.call(ctx, call, FileTimeout, nil)
	if owner != "" && unknownCall(err) {
		return nil, ErrAgentOutdated
	}
	if err != nil {
		return nil, err
	}
	if out := r.GetMakeFile(); out.GetMade() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a make with neither what it made nor a refusal", s.name)
}

// MoveFile asks the agent to move or rename what's at from. confirmedFrom and
// confirmedTo are the paths a passkey confirmed, if any.
func (s *Session) MoveFile(ctx context.Context, from, to, confirmedFrom, confirmedTo string) (*agentv1.MoveFileResult, error) {
	call := &agentv1.MoveFileCall{From: from, To: to, ConfirmedFrom: confirmedFrom, ConfirmedTo: confirmedTo}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_MoveFile{MoveFile: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetMoveFile(); out.GetMoved() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a move with neither where it went nor a refusal", s.name)
}

// DeleteFile asks the agent to delete what's at path, to Recently deleted or for
// good. confirmed is the path a passkey confirmed, if any.
func (s *Session) DeleteFile(ctx context.Context, path string, forGood bool, confirmed string) (*agentv1.DeleteFileResult, error) {
	call := &agentv1.DeleteFileCall{Path: path, ForGood: forGood, ConfirmedPath: confirmed}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_DeleteFile{DeleteFile: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetDeleteFile(); out.GetDeleted() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a delete with neither what it deleted nor a refusal", s.name)
}

// ListDeleted asks the agent what's in Recently deleted.
func (s *Session) ListDeleted(ctx context.Context) (*dockwellv1.ListDeletedFilesResponse, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ListDeleted{ListDeleted: &agentv1.ListDeletedCall{}}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetListDeleted(); out.GetListing() != nil {
		return out.GetListing(), nil
	}
	return nil, fmt.Errorf("%s's agent answered a list of what's deleted with nothing", s.name)
}

// RestoreFile asks the agent to put back what was deleted. confirmed is the path a
// passkey confirmed, if any.
func (s *Session) RestoreFile(ctx context.Context, id, confirmed string) (*agentv1.RestoreFileResult, error) {
	call := &agentv1.RestoreFileCall{Id: id, ConfirmedPath: confirmed}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_RestoreFile{RestoreFile: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetRestoreFile(); out.GetRestored() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a put back with neither where it went nor a refusal", s.name)
}

// PurgeDeleted asks the agent to delete for good what's in Recently deleted.
func (s *Session) PurgeDeleted(ctx context.Context, id string) (*agentv1.PurgeDeletedResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_PurgeDeleted{PurgeDeleted: &agentv1.PurgeDeletedCall{Id: id}}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetPurgeDeleted(); out.GetPurged() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered a delete from Recently deleted with neither what went nor a refusal", s.name)
}

// CompressFiles asks the agent to start a background compress job packing paths
// into a new .zip file at archivePath. confirmed is the archivePath a passkey
// confirmed, if any.
func (s *Session) CompressFiles(ctx context.Context, paths []string, archivePath, confirmed, owner, jobID, record string) (*agentv1.CompressFilesResult, error) {
	call := &agentv1.CompressFilesCall{Paths: paths, ArchivePath: archivePath, ConfirmedPath: confirmed, Owner: owner, JobId: jobID, Record: record}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_CompressFiles{CompressFiles: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetCompressFiles(); out.GetJob() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered compressing files with neither a job nor a refusal", s.name)
}

// ExtractArchive asks the agent to start a background extract job unpacking an
// existing archive at path into a new folder beside it. confirmedArchive and
// confirmedDst are the archive and destination folder paths a passkey confirmed.
func (s *Session) ExtractArchive(ctx context.Context, path, confirmedArchive, confirmedDst, owner, jobID, record string) (*agentv1.ExtractArchiveResult, error) {
	call := &agentv1.ExtractArchiveCall{Path: path, ConfirmedArchive: confirmedArchive, ConfirmedPath: confirmedDst, Owner: owner, JobId: jobID, Record: record}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ExtractArchive{ExtractArchive: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetExtractArchive(); out.GetJob() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered extracting an archive with neither a job nor a refusal", s.name)
}

// GetArchiveJob asks the agent for the current state of one archive job.
func (s *Session) GetArchiveJob(ctx context.Context, jobID, owner, downloadOwner string) (*agentv1.GetArchiveJobResult, error) {
	call := &agentv1.GetArchiveJobCall{JobId: jobID, Owner: owner, DownloadOwner: downloadOwner}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_GetArchiveJob{GetArchiveJob: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetGetArchiveJob(); out.GetJob() != nil || out.GetRefusal() != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered an archive job check with nothing", s.name)
}

// ListArchiveJobs asks the agent for active and recent archive jobs for owner.
func (s *Session) ListArchiveJobs(ctx context.Context, owner, downloadOwner string) (*agentv1.ListArchiveJobsResult, error) {
	call := &agentv1.ListArchiveJobsCall{Owner: owner, DownloadOwner: downloadOwner}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ListArchiveJobs{ListArchiveJobs: call}}, FileTimeout, nil)
	if err != nil {
		return nil, err
	}
	if out := r.GetListArchiveJobs(); out != nil {
		return out, nil
	}
	return nil, fmt.Errorf("%s's agent answered listing archive jobs with nothing", s.name)
}
