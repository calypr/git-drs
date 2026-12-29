package upload

import (
	"log/slog"

	"github.com/calypr/git-drs/pkg/drs/connection"
	sytransfer "github.com/calypr/syfon/client/transfer"
)

type pushScope struct {
	Organization string
	Project      string
	Bucket       string
	StoragePref  string
}

// Tuning configures upload sizing and concurrency for one push.
type Tuning struct {
	ForceUpload        bool
	MultiPartThreshold int64
	UploadConcurrency  int
}

type pushRuntime struct {
	API            *connection.Connection
	Backend        sytransfer.MultipartBackend
	Logger         *slog.Logger
	Scope          pushScope
	Tuning         Tuning
	ObjectsRoot    string
	DRSObjectsRoot string
}

func newPushRuntime(cl *connection.Connection, options Options) *pushRuntime {
	if cl == nil {
		return &pushRuntime{}
	}
	var backend sytransfer.MultipartBackend
	if cl.Client != nil {
		backend = cl.Client.Data()
	}
	return &pushRuntime{
		API:     cl,
		Backend: backend,

		Logger: cl.Logger,
		Scope: pushScope{
			Organization: cl.Organization,
			Project:      cl.ProjectId,
			Bucket:       cl.BucketName,
			StoragePref:  cl.StoragePrefix,
		},
		Tuning:         options.Tuning,
		ObjectsRoot:    options.ObjectsRoot,
		DRSObjectsRoot: options.DRSObjectsRoot,
	}
}
