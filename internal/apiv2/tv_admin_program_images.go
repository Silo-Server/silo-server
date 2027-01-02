package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVProgramImagesService reads and clears the saved program images. The
// settings service may be one.
type AdminTVProgramImagesService interface {
	ReadTVProgramImages(context.Context) (tv.ProgramImageStatus, error)
	ClearTVProgramImages(context.Context) (tv.ProgramImageStatus, error)
}

// AdminTVProgramImages is how the server that answers saves the pictures
// guides name for programs, and what it has saved.
type AdminTVProgramImages struct {
	Running         bool   `json:"running" doc:"Whether this server saves pictures. False when it has no live channels, or could open no folder"`
	Storage         string `json:"storage" enum:"server,bucket" doc:"Where they are saved now. It differs from program_image_storage until the server restarts, or when artwork is no longer in a bucket"`
	BucketAvailable bool   `json:"bucket_available" doc:"Whether artwork is kept in a bucket, so that program_image_storage can be bucket"`
	Dir             string `json:"dir,omitempty" doc:"The folder in use on this server. With storage bucket it holds copies of what this server served. Absent when running is false" example:"/var/lib/silo/cache/tv-program-images"`
	DirSource       string `json:"dir_source,omitempty" enum:"default,setting,environment,temporary" doc:"Where dir comes from. environment: SILO_TV_PROGRAM_IMAGE_CACHE_DIR, and program_image_dir cannot be changed. temporary: the folder that should be used could not be opened, and pictures are lost when the server stops. Absent when running is false; treat a value the client does not know as setting"`
	DefaultDir      string `json:"default_dir,omitempty" doc:"The folder an empty program_image_dir means" example:"/var/lib/silo/cache/tv-program-images"`
	DirLocked       bool   `json:"dir_locked" doc:"Whether the server's environment sets the folder, so that a write of program_image_dir is refused"`
	RestartRequired bool   `json:"restart_required" doc:"Whether the settings name another storage or folder than the one in use, which applies when the server restarts"`
	ImageCount      int    `json:"image_count" minimum:"0" doc:"Saved pictures: on this server, or in the bucket"`
	UsedBytes       int64  `json:"used_bytes" minimum:"0" doc:"The space they take. A picture put in a bucket by an older server counts from its next weekly check"`
}

// AdminTVProgramImagesOutput is both operations' response.
type AdminTVProgramImagesOutput struct {
	Body AdminTVProgramImages
}

func adminTVProgramImagesOf(s tv.ProgramImageStatus) *AdminTVProgramImagesOutput {
	return &AdminTVProgramImagesOutput{Body: AdminTVProgramImages{Running: s.Running, Storage: string(s.Storage), BucketAvailable: s.BucketAvailable,
		Dir: s.Dir, DirSource: string(s.DirSource), DefaultDir: s.DefaultDir, DirLocked: s.DirLocked, RestartRequired: s.RestartRequired,
		ImageCount: s.Images, UsedBytes: s.Bytes}}
}

func registerAdminTVProgramImages(reg *Registry) {
	register := func(op Operation, run func(AdminTVProgramImagesService, context.Context) (tv.ProgramImageStatus, error)) {
		Register(reg, op, func(ctx context.Context, _ *struct{}) (*AdminTVProgramImagesOutput, error) {
			service, ok := reg.deps.AdminTVSettings.(AdminTVProgramImagesService)
			if !ok {
				return nil, unavailable(tvDomain)
			}
			status, err := run(service, ctx)
			if err != nil {
				return nil, serviceProblem(err)
			}
			return adminTVProgramImagesOf(status), nil
		})
	}
	register(Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/tv/program-images", "getAdminTVProgramImages", "tv",
		"Read how the server that answers saves the pictures guides name for programs: where, in which folder, and how much space they take. The program_image_* members of the TV settings change it."),
		Class: ClassActingAdmin, ServiceBacked: true}, AdminTVProgramImagesService.ReadTVProgramImages)
	register(Operation{Operation: humaOp(http.MethodPost, Prefix+"/admin/tv/program-images/clear", "clearAdminTVProgramImages", "tv",
		"Remove every saved program picture: on the server that answers at once, on the others within half a minute, and in the bucket, whose objects go within a few days. Pictures are saved again as they are seen. Library artwork and channel logos are not touched."),
		Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, RetrySafety: RetrySafetyNaturalIdempotent}, AdminTVProgramImagesService.ClearTVProgramImages)
}
