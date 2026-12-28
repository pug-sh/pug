package dashboards

import (
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/apperr"
	shareddashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1"
)

// An assistant reads that a tile can't be shown and edits the rest around it. unreadable is
// only for reading: sent back it changes nothing, whatever tile it is on.
func TestATileItCantRead(t *testing.T) {
	f := newFixture(t, "")
	ctx, _ := f.newProject(t)
	created := f.upsert(t, ctx, shareddashboardsv1.UpsertRequest_builder{
		DisplayName: proto.String("Growth"),
		Tiles: []*shareddashboardsv1.Tile{
			shareddashboardsv1.Tile_builder{DisplayName: proto.String("Signups"), Spec: trendsSpec("signup"), Position: pos(0, 0, 6, 22)}.Build(),
			shareddashboardsv1.Tile_builder{DisplayName: proto.String("Notes"), Markdown: proto.String("Old"), Position: pos(6, 0, 4, 16)}.Build(),
		},
	}.Build())
	id, chart, notes := created.GetId(), created.GetTileIds()[0], created.GetTileIds()[1]
	if _, err := f.pg.PgW.Exec(ctx, `update dashboard_tiles set insight_query = '{"insightType": "INSIGHT_TYPE_FROM_LATER"}' where id = $1`, chart); err != nil {
		t.Fatal(err)
	}
	edit := func(updateTime *timestamppb.Timestamp, tiles ...*shareddashboardsv1.Tile) *shareddashboardsv1.UpsertRequest {
		t.Helper()
		req := shareddashboardsv1.UpsertRequest_builder{Id: proto.String(id), UpdateTime: updateTime, Tiles: tiles}.Build()
		if err := protovalidate.Validate(req); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		return req
	}
	read := func() map[string]*shareddashboardsv1.Tile {
		t.Helper()
		tiles := map[string]*shareddashboardsv1.Tile{}
		for _, tile := range f.get(t, ctx, id).GetTiles() {
			tiles[tile.GetId()] = tile
		}
		return tiles
	}

	want := tile(chart, "Signups")
	want.SetPosition(pos(0, 0, 6, 22))
	want.SetUnreadable(true)
	if got := read()[chart]; !proto.Equal(got, want) {
		t.Fatalf("read %v, want %v", got, want)
	}

	var stored, after string
	const row = `select row_to_json(t)::text from dashboard_tiles t where id = $1`
	if err := f.pg.PgW.QueryRow(ctx, row, chart).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	saved := f.upsert(t, ctx, edit(created.GetUpdateTime(), want,
		shareddashboardsv1.Tile_builder{Id: proto.String(notes), Markdown: proto.String("New"), Unreadable: proto.Bool(true)}.Build(),
		shareddashboardsv1.Tile_builder{DisplayName: proto.String("Added"), Markdown: proto.String("Hi"), Unreadable: proto.Bool(true)}.Build(),
	))
	if err := f.pg.PgW.QueryRow(ctx, row, chart).Scan(&after); err != nil || after != stored {
		t.Errorf("sent back, the tile changed (%v):\n got %s\nwant %s", err, after, stored)
	}
	tiles := read()
	for id, body := range map[string]string{notes: "New", saved.GetTileIds()[2]: "Hi"} {
		if got := tiles[id]; got.GetMarkdown() != body || got.HasUnreadable() {
			t.Errorf("tile %s = %v, want %q and no unreadable", id, got, body)
		}
	}

	_, err := f.srv.Upsert(ctx, connect.NewRequest(edit(saved.GetUpdateTime(),
		shareddashboardsv1.Tile_builder{Id: proto.String(chart), Spec: trendsSpec("signup")}.Build())))
	wantRefused(t, err, connect.CodeInvalidArgument, apperr.ReasonInvalidTileContent)
}
