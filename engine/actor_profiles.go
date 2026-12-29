package engine

import (
	"net/http"

	"github.com/metatube-community/metatube-sdk-go/actorimage"
	"github.com/metatube-community/metatube-sdk-go/provider/actorprofile"
)

// WithActorProfiles enables public profile lookups and a separate, anonymous portrait client.
func WithActorProfiles(transport http.RoundTripper, bitfanSites ...string) Option {
	return func(e *Engine) {
		pages := actorprofile.NewPages(transport)
		WithActorSupplementSource(actorprofile.NewBitfan(pages, bitfanSites...))(e)
		WithActorSupplementSource(actorprofile.NewSOD(pages))(e)
		WithActorSupplementSource(actorprofile.NewFunstar(pages))(e)
		WithActorImagePipeline(actorimage.NewStore(transport))(e)
	}
}
