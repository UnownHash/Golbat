package decoder

import (
	"encoding/json"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/guregu/null/v6"

	"golbat/pogo"
)

func TestFortImagesJson(t *testing.T) {
	if got := fortImagesJson(nil); got.Valid {
		t.Errorf("empty gallery = %q, want NULL", got.String)
	}

	images := []*pogo.TitanGameClientPhotoGalleryPoiImageProto{
		{ImageId: "b", PoiId: "p", SubmitterCodename: "ash", ImageUrl: "https://img/b", CreationTimestampMs: 200,
			HasPlayerVoted: true, NumVotesFromGame: 2, NumVotesNianticWide: 5},
		{ImageId: ""}, // nothing to key it by
		{ImageId: "a", PoiId: "p", ImageUrl: "https://img/a", CreationTimestampMs: 100},
	}
	const want = `[{"image_id":"a","image_url":"https://img/a","creation_timestamp_ms":100,"num_votes_from_game":0,"num_votes_niantic_wide":0},` +
		`{"image_id":"b","image_url":"https://img/b","creation_timestamp_ms":200,"num_votes_from_game":2,"num_votes_niantic_wide":5}]`
	got := fortImagesJson(images)
	if !got.Valid || got.String != want {
		t.Errorf("gallery = %s\nwant      %s", got.String, want)
	}

	// The order the server answers in must not change what is stored.
	images[0], images[2] = images[2], images[0]
	if again := fortImagesJson(images); again != got {
		t.Errorf("reordered gallery = %s", again.String)
	}
}

func TestFortImagesChanged(t *testing.T) {
	raw := func(s string) *json.RawMessage { r := json.RawMessage(s); return &r }
	cases := []struct {
		name     string
		old, new *json.RawMessage
		want     bool
	}{
		{"both unset", nil, nil, false},
		{"first gallery", nil, raw(`[{"image_id":"a"}]`), true},
		{"gallery emptied", raw(`[{"image_id":"a"}]`), nil, true},
		{"unchanged", raw(`[{"image_id":"a","num_votes_niantic_wide":1}]`), raw(`[{"image_id":"a","num_votes_niantic_wide":1}]`), false},
		{"vote moved", raw(`[{"image_id":"a","num_votes_niantic_wide":1}]`), raw(`[{"image_id":"a","num_votes_niantic_wide":2}]`), true},
	}
	for _, c := range cases {
		if got := fortImagesChanged(c.old, c.new); got != c.want {
			t.Errorf("%s: changed = %v, want %v", c.name, got, c.want)
		}
	}
}

// A pokestop that becomes a gym (or back) keeps its gallery: it belongs to the
// POI, not the fort type. A gallery already on the target is left alone.
func TestSharedFortFieldsCarryImages(t *testing.T) {
	gallery := null.StringFrom(`[{"image_id":"i1"}]`)

	gym := &Gym{}
	gym.ApplySharedFields((&Pokestop{PokestopData: PokestopData{Images: gallery}}).GetSharedFields())
	if gym.Images != gallery {
		t.Errorf("gym images = %v, want %v", gym.Images, gallery)
	}

	stop := &Pokestop{}
	stop.ApplySharedFields((&Gym{GymData: GymData{Images: gallery}}).GetSharedFields())
	if stop.Images != gallery {
		t.Errorf("pokestop images = %v, want %v", stop.Images, gallery)
	}

	newer := null.StringFrom(`[{"image_id":"i2"}]`)
	kept := &Gym{GymData: GymData{Images: newer}}
	kept.ApplySharedFields((&Pokestop{PokestopData: PokestopData{Images: gallery}}).GetSharedFields())
	if kept.Images != newer {
		t.Errorf("existing gym images overwritten: %v", kept.Images)
	}
}

// The images field publishes the gallery shape to OpenAPI and passes the
// stored bytes through unchanged.
func TestFortImagesRaw(t *testing.T) {
	stored := `[{"image_id":"i1","image_url":"u","creation_timestamp_ms":1,"num_votes_from_game":2,"num_votes_niantic_wide":3}]`
	out, err := json.Marshal(struct {
		Images ApiFortImagesRaw `json:"images"`
	}{fortImagesRaw(null.StringFrom(stored))})
	if err != nil || string(out) != `{"images":`+stored+`}` {
		t.Errorf("marshal = %s, %v", out, err)
	}
	for _, s := range []null.String{{}, null.StringFrom(""), null.StringFrom("{not json")} {
		if got := fortImagesRaw(s); got != nil {
			t.Errorf("fortImagesRaw(%v) = %s, want nil", s, got)
		}
	}

	r := huma.NewMapRegistry("#/components/schemas/", huma.DefaultSchemaNamer)
	schema := ApiFortImagesRaw(nil).Schema(r)
	if schema.Type != huma.TypeArray || schema.Items == nil {
		t.Fatalf("schema = %+v, want an array", schema)
	}
	item := r.SchemaFromRef(schema.Items.Ref)
	if item == nil {
		t.Fatalf("item schema %q not registered", schema.Items.Ref)
	}
	for _, field := range []string{"image_id", "image_url", "creation_timestamp_ms", "num_votes_from_game", "num_votes_niantic_wide"} {
		if _, ok := item.Properties[field]; !ok {
			t.Errorf("ApiFortImage schema lacks %q", field)
		}
	}
}
