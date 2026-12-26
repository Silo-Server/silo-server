package apiv2

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVChannelLogoForm is the putAdminTVChannelLogo body. The part's
// declared type is not what admits a logo: application/octet-stream in the
// list makes the framework pass any part on, and the service judges the
// bytes. The image types are listed for the document.
type AdminTVChannelLogoForm struct {
	Image huma.FormFile `form:"image" contentType:"image/jpeg,image/png,image/webp,application/octet-stream" required:"true"`
}

type AdminTVChannelLogoInput struct {
	ChannelID   string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	RawBody     huma.MultipartFormFiles[AdminTVChannelLogoForm]
}

// AdminTVChannelOnScreenLogoForm is the putAdminTVChannelOnScreenLogo body, a
// type of its own because the document names a form once.
type AdminTVChannelOnScreenLogoForm struct {
	Image huma.FormFile `form:"image" contentType:"image/jpeg,image/png,image/webp,application/octet-stream" required:"true"`
}

type AdminTVChannelOnScreenLogoInput struct {
	ChannelID   string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	RawBody     huma.MultipartFormFiles[AdminTVChannelOnScreenLogoForm]
}

func registerAdminTVChannelLogo(reg *Registry) {
	logo := adminTVChannelImage{
		path: "/channels/{channel_id}/logo", putID: "putAdminTVChannelLogo", deleteID: "deleteAdminTVChannelLogo",
		putDoc:    "Replace a TV channel's logo with an uploaded image (multipart form, part `image`: JPEG, PNG or WebP by its bytes, whatever type the part declares, at most 10 MiB). The server decodes the image, which refuses a file that is not one, strips its metadata and stores it as WebP with transparency kept, as it stores collection artwork; viewers get it at most 300 pixels wide as the channel's logo_url. The answer is the channel with its new validator.",
		deleteDoc: "Remove a TV channel's logo. The channel gets a new validator when it had a logo and keeps its own when it had none: read the channel again for it.",
		set:       AdminTVService.SetAdminTVChannelLogo, remove: AdminTVService.DeleteAdminTVChannelLogo,
	}
	Register(reg, logo.put(), func(ctx context.Context, in *AdminTVChannelLogoInput) (*AdminTVChannelOutput, error) {
		form := in.RawBody.Data()
		if form == nil {
			form = &AdminTVChannelLogoForm{}
		}
		return logo.upload(ctx, reg, in.ChannelID, in.IfMatch, in.IfNoneMatch, form.Image)
	})
	logo.registerDelete(reg)

	onScreen := adminTVChannelImage{
		path: "/channels/{channel_id}/on-screen-logo", putID: "putAdminTVChannelOnScreenLogo", deleteID: "deleteAdminTVChannelOnScreenLogo",
		putDoc:    "Upload the image a scheduled TV channel shows over its picture in place of its logo, as putAdminTVChannelLogo uploads the logo: the same form, formats, limit and handling. Viewers get it at most 500 pixels wide as the channel's on_screen_logo_url. It shows while on_screen_logo is on; uploading does not turn that on. A live channel answers 422.",
		deleteDoc: "Remove the image a TV channel shows over its picture in place of its logo; the logo shows again. The channel gets a new validator when it had one and keeps its own when it had none: read the channel again for it.",
		set:       AdminTVService.SetAdminTVChannelOnScreenLogo, remove: AdminTVService.DeleteAdminTVChannelOnScreenLogo,
	}
	Register(reg, onScreen.put(), func(ctx context.Context, in *AdminTVChannelOnScreenLogoInput) (*AdminTVChannelOutput, error) {
		form := in.RawBody.Data()
		if form == nil {
			form = &AdminTVChannelOnScreenLogoForm{}
		}
		return onScreen.upload(ctx, reg, in.ChannelID, in.IfMatch, in.IfNoneMatch, form.Image)
	})
	onScreen.registerDelete(reg)
}

// adminTVChannelImage is the upload and removal of one of a channel's images.
type adminTVChannelImage struct {
	path, putID, deleteID, putDoc, deleteDoc string
	set                                      func(AdminTVService, context.Context, string, int64, []byte) (tv.AdminChannel, error)
	remove                                   func(AdminTVService, context.Context, string, int64) (tv.AdminChannel, error)
}

func (image adminTVChannelImage) put() Operation {
	put := adminTVGuardedOperation(http.MethodPut, image.path, image.putID, image.putDoc,
		http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable)
	put.MaxBodyBytes = maxPosterBytes + posterFormOverhead
	return put
}

func (image adminTVChannelImage) upload(ctx context.Context, reg *Registry, channelID, ifMatch, ifNoneMatch string, file huma.FormFile) (*AdminTVChannelOutput, error) {
	svc, p := reg.adminTV()
	if p != nil {
		return nil, p
	}
	if !file.IsSet {
		return nil, validationProblem("body.image", codeRequired, "an image is required")
	}
	if file.Size > handlers.TVChannelLogoMaxBytes {
		return nil, NewProblem(TypePayloadTooLarge, "The logo exceeds 10 MiB.")
	}
	data, err := io.ReadAll(io.LimitReader(file, handlers.TVChannelLogoMaxBytes+1))
	if err != nil {
		return nil, NewProblem(TypeInternalError, "Could not read the logo.")
	}
	if len(data) > handlers.TVChannelLogoMaxBytes {
		return nil, NewProblem(TypePayloadTooLarge, "The logo exceeds 10 MiB.")
	}
	return reg.adminTVChannelLogoWrite(ctx, svc, channelID, ifMatch, ifNoneMatch, func(current tv.AdminChannel) (tv.AdminChannel, error) {
		channel, err := image.set(svc, ctx, current.ID, current.Revision, data)
		// A file the image library cannot read is the request's image
		// part being wrong, whatever its declared type said.
		if refused, ok := errors.AsType[*handlers.APIError](err); ok && refused.Status == http.StatusBadRequest {
			return tv.AdminChannel{}, validationProblem("body.image", codeInvalid, refused.Message)
		}
		return channel, err
	})
}

func (image adminTVChannelImage) registerDelete(reg *Registry) {
	Register(reg, adminTVGuardedOperation(http.MethodDelete, image.path, image.deleteID, image.deleteDoc, http.StatusNotFound),
		func(ctx context.Context, in *AdminTVChannelIDInput) (*struct{}, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVChannelNoun, reg.loadAdminTVChannel(ctx, svc, in.ChannelID),
				func(current tv.AdminChannel) (tv.AdminChannel, error) {
					return image.remove(svc, ctx, current.ID, current.Revision)
				})
			if p != nil {
				return nil, p
			}
			return nil, nil
		})
}

func (reg *Registry) adminTVChannelLogoWrite(ctx context.Context, svc AdminTVService, id, ifMatch, ifNoneMatch string, write func(tv.AdminChannel) (tv.AdminChannel, error)) (*AdminTVChannelOutput, error) {
	channel, p := adminTVGuarded(ifMatch, ifNoneMatch, adminTVChannelNoun, reg.loadAdminTVChannel(ctx, svc, id), write)
	if p != nil {
		return nil, p
	}
	body := adminTVChannelOf(ctx, channel)
	return &AdminTVChannelOutput{ETag: body.ETag, Body: body}, nil
}
