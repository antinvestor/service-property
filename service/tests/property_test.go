package tests

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	commonv1 "buf.build/gen/go/antinvestor/common/protocolbuffers/go/common/v1"
	propertyv1connect "buf.build/gen/go/antinvestor/property/connectrpc/go/v2/v1/propertyv1connect"
	propertyv1 "buf.build/gen/go/antinvestor/property/protocolbuffers/go/v1"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/antinvestor/service-property/config"
	"github.com/antinvestor/service-property/service/handlers"
	"github.com/antinvestor/service-property/service/models"
	"github.com/antinvestor/service-property/service/repository"
	"github.com/pitabwire/frame/v3"
	fconfig "github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const migrationPath = "../../migrations/0001"

type PropertySuite struct {
	frametests.FrameBaseTestSuite
}

func TestPropertySuite(t *testing.T) {
	suite.Run(t, &PropertySuite{})
}

func (s *PropertySuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{
			testpostgres.NewWithOpts("service_property", definition.WithUserName("test")),
		}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

// newService starts a frame service on its own randomised, migrated database
// and returns a Connect client wired to the real handlers in-process.
func (s *PropertySuite) newService(t *testing.T) (context.Context, propertyv1connect.PropertyServiceClient, pool.Pool) {
	t.Helper()
	ctx := t.Context()

	depOpt := definition.NewDependancyOption("postgres", "property", s.Resources())
	testDS, cleanup, err := depOpt.ByIsDatabase(ctx).GetRandomisedDS(ctx, depOpt.Prefix())
	require.NoError(t, err)
	t.Cleanup(func() { cleanup(context.Background()) })

	cfg, err := fconfig.FromEnv[config.PropertyConfig]()
	require.NoError(t, err)
	cfg.RunServiceSecurely = false
	cfg.ServerPort = ""
	cfg.AuthorizationMode = fconfig.AuthorizationModeDisabled
	// Migrate pins one connection for its lock and runs queries on another.
	cfg.DatabaseMaxOpenConnections = 2
	cfg.DatabaseMaxIdleConnections = 0
	cfg.DatabasePrimaryURL = []string{testDS.String()}
	cfg.DatabaseReplicaURL = []string{}

	ctx, svc := frame.NewServiceWithContext(ctx,
		frame.WithName("property tests"),
		frame.WithConfig(&cfg),
		frame.WithDatastore(),
		frametests.WithNoopDriver(),
	)
	t.Cleanup(func() { svc.Stop(context.Background()) })

	require.NoError(t, repository.Migrate(ctx, svc.DatastoreManager(), migrationPath))

	dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
	require.NotNil(t, dbPool)

	server := connect.NewServer()
	propertyv1connect.RegisterPropertyServiceHandler(server, &handlers.PropertyServer{DBPool: dbPool})
	client := propertyv1connect.NewPropertyServiceClient(connect.NewClient(connectinprocess.New(server)))

	return ctx, client, dbPool
}

func (s *PropertySuite) TestMigrate_CreatesAllModelTables() {
	t := s.T()
	ctx, _, dbPool := s.newService(t)

	migrator := dbPool.DB(ctx, false).Migrator()
	cases := []struct {
		model   any
		columns []string
	}{
		{&models.PropertyType{}, []string{"name", "description", "extra"}},
		{&models.Locality{}, []string{"parent_id", "name", "point", "boundary", "extra"}},
		{&models.PropertyState{}, []string{"property_id", "name", "state", "status"}},
		{&models.Property{}, []string{"parent_id", "property_type_id", "locality_id", "name", "started_at", "state_id"}},
		{&models.Subscription{}, []string{"property_id", "profile_id", "role", "expires_at"}},
	}
	for _, tc := range cases {
		require.Truef(t, migrator.HasTable(tc.model), "table for %T was not created", tc.model)
		for _, column := range append([]string{"id", "tenant_id", "partition_id", "created_at", "deleted_at"}, tc.columns...) {
			require.Truef(t, migrator.HasColumn(tc.model, column), "%T is missing column %s", tc.model, column)
		}
	}
}

func (s *PropertySuite) TestAddLocality_ValidatesGeometry() {
	t := s.T()
	ctx, client, _ := s.newService(t)

	const point = `{"type":"Point","coordinates":[36.8219,-1.2921]}`
	const polygon = `{"type":"Polygon","coordinates":[[[36.8,-1.3],[36.9,-1.3],[36.9,-1.2],[36.8,-1.3]]]}`

	cases := []struct {
		name     string
		locality *propertyv1.Locality
		wantErr  bool
		check    func(t *testing.T, got *propertyv1.Locality)
	}{
		{
			name:     "point is stored as point",
			locality: &propertyv1.Locality{Name: "Nairobi", Feature: &propertyv1.Locality_Point{Point: point}},
			check: func(t *testing.T, got *propertyv1.Locality) {
				require.JSONEq(t, point, got.GetPoint())
			},
		},
		{
			name:     "polygon is stored as boundary",
			locality: &propertyv1.Locality{Name: "CBD", Feature: &propertyv1.Locality_Boundary{Boundary: polygon}},
			check: func(t *testing.T, got *propertyv1.Locality) {
				require.JSONEq(t, polygon, got.GetBoundary())
			},
		},
		{
			name:     "polygon supplied as point is rejected",
			locality: &propertyv1.Locality{Name: "bad", Feature: &propertyv1.Locality_Point{Point: polygon}},
			wantErr:  true,
		},
		{
			name:     "point supplied as boundary is rejected",
			locality: &propertyv1.Locality{Name: "bad", Feature: &propertyv1.Locality_Boundary{Boundary: point}},
			wantErr:  true,
		},
		{
			name:     "malformed geojson is rejected",
			locality: &propertyv1.Locality{Name: "bad", Feature: &propertyv1.Locality_Point{Point: "{not json"}},
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := client.AddLocality(ctx, &propertyv1.AddLocalityRequest{Data: tc.locality})
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, resp.GetData().GetId())
			require.Equal(t, tc.locality.GetName(), resp.GetData().GetName())
			tc.check(t, resp.GetData())
		})
	}
}

func (s *PropertySuite) TestDeleteLocality_RemovesLocality() {
	t := s.T()
	ctx, client, _ := s.newService(t)

	added, err := client.AddLocality(ctx, &propertyv1.AddLocalityRequest{Data: &propertyv1.Locality{
		Name:    "Kisumu",
		Feature: &propertyv1.Locality_Point{Point: `{"type":"Point","coordinates":[34.76,-0.09]}`},
	}})
	require.NoError(t, err)

	deleted, err := client.DeleteLocality(ctx, &propertyv1.DeleteLocalityRequest{Id: added.GetData().GetId()})
	require.NoError(t, err)
	require.True(t, deleted.GetSuccess())

	_, err = client.DeleteLocality(ctx, &propertyv1.DeleteLocalityRequest{Id: added.GetData().GetId()})
	require.Error(t, err, "deleting an already deleted locality must fail")
}

func (s *PropertySuite) TestListPropertyType_FiltersByName() {
	t := s.T()
	ctx, client, _ := s.newService(t)

	for _, name := range []string{"Apartment", "Farm", "Office Block"} {
		_, err := client.AddPropertyType(ctx, &propertyv1.AddPropertyTypeRequest{Data: &propertyv1.PropertyType{Name: name}})
		require.NoError(t, err)
	}

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "empty query lists all", query: "", want: []string{"Apartment", "Farm", "Office Block"}},
		{name: "query matches case-insensitively", query: "farm", want: []string{"Farm"}},
		{name: "query matches substring", query: "block", want: []string{"Office Block"}},
		{name: "no match sends nothing", query: "castle", want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := client.ListPropertyType(ctx, &propertyv1.ListPropertyTypeRequest{Query: tc.query})
			require.NoError(t, err)
			var got []string
			for _, pt := range receiveAll(t, stream.Receive, stream.Close) {
				for _, item := range pt.GetData() {
					got = append(got, item.GetName())
				}
			}
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

func (s *PropertySuite) TestPropertyLifecycle_TracksStateAndSubscriptions() {
	t := s.T()
	ctx, client, dbPool := s.newService(t)

	ptResp, err := client.AddPropertyType(ctx, &propertyv1.AddPropertyTypeRequest{Data: &propertyv1.PropertyType{Name: "Plot"}})
	require.NoError(t, err)

	extra, err := structpb.NewStruct(map[string]any{"acres": "2"})
	require.NoError(t, err)
	startedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	created, err := client.CreateProperty(ctx, &propertyv1.CreatePropertyRequest{Data: &propertyv1.Property{
		Name:         "Riverside plot",
		Description:  "plot by the river",
		PropertyType: &propertyv1.PropertyType{Id: ptResp.GetData().GetId()},
		Extra:        extra,
		StartedAt:    timestamppb.New(startedAt),
	}})
	require.NoError(t, err)
	propertyID := created.GetData().GetId()
	require.NotEmpty(t, propertyID)
	require.Equal(t, "Plot", created.GetData().GetPropertyType().GetName())
	require.True(t, startedAt.Equal(created.GetData().GetStartedAt().AsTime()))

	state, err := client.StateOfProperty(ctx, &propertyv1.StateOfPropertyRequest{Id: propertyID})
	require.NoError(t, err)
	require.Equal(t, commonv1.STATE_CREATED, state.GetData().GetState())

	updateExtra, err := structpb.NewStruct(map[string]any{"fenced": "yes"})
	require.NoError(t, err)
	updated, err := client.UpdateProperty(ctx, &propertyv1.UpdatePropertyRequest{
		Id: propertyID, Name: "Riverside plot A", Extras: updateExtra,
	})
	require.NoError(t, err)
	require.Equal(t, "Riverside plot A", updated.GetData().GetName())
	require.Equal(t, "plot by the river", updated.GetData().GetDescription(), "empty description must not overwrite")
	require.Equal(t, map[string]any{"acres": "2", "fenced": "yes"}, updated.GetData().GetExtra().AsMap())

	search, err := client.SearchProperty(ctx, &propertyv1.SearchPropertyRequest{Query: "%riverside%"})
	require.NoError(t, err)
	var found []string
	for _, resp := range receiveAll(t, search.Receive, search.Close) {
		for _, p := range resp.GetData() {
			found = append(found, p.GetId())
		}
	}
	require.Equal(t, []string{propertyID}, found)

	sub, err := client.AddSubscription(ctx, &propertyv1.AddSubscriptionRequest{Data: &propertyv1.Subscription{
		PropertyId: propertyID, ProfileId: "profile-1", Role: "owner",
		ExpiresAt: timestamppb.New(startedAt.AddDate(1, 0, 0)),
	}})
	require.NoError(t, err)
	_, err = client.AddSubscription(ctx, &propertyv1.AddSubscriptionRequest{Data: &propertyv1.Subscription{
		PropertyId: propertyID, ProfileId: "profile-2", Role: "tenant",
	}})
	require.NoError(t, err)

	subs, err := client.ListSubscription(ctx, &propertyv1.ListSubscriptionRequest{PropertyId: propertyID, Query: "own"})
	require.NoError(t, err)
	var roles []string
	for _, resp := range receiveAll(t, subs.Receive, subs.Close) {
		for _, item := range resp.GetData() {
			roles = append(roles, item.GetRole())
		}
	}
	require.Equal(t, []string{"owner"}, roles)

	delSub, err := client.DeleteSubscription(ctx, &propertyv1.DeleteSubscriptionRequest{Id: sub.GetData().GetId()})
	require.NoError(t, err)
	require.True(t, delSub.GetSuccess())

	_, err = client.AddSubscription(ctx, &propertyv1.AddSubscriptionRequest{Data: &propertyv1.Subscription{
		PropertyId: "unknown-property", ProfileId: "profile-3",
	}})
	require.Error(t, err, "subscribing to an unknown property must fail")

	deleted, err := client.DeleteProperty(ctx, &propertyv1.DeletePropertyRequest{Id: propertyID})
	require.NoError(t, err)
	require.True(t, deleted.GetSuccess())

	_, err = client.StateOfProperty(ctx, &propertyv1.StateOfPropertyRequest{Id: propertyID})
	require.Error(t, err, "a deleted property must no longer be readable")

	_, err = client.DeleteProperty(ctx, &propertyv1.DeletePropertyRequest{Id: propertyID})
	require.Error(t, err, "deleting an already deleted property must fail")

	// The row is soft-deleted and points at the DELETED state it recorded.
	var stored models.Property
	require.NoError(t, dbPool.DB(ctx, true).Unscoped().First(&stored, "id = ?", propertyID).Error)
	require.True(t, stored.DeletedAt.Valid, "property must be soft-deleted")
	deletedState, err := repository.NewPropertyStateRepository(dbPool).GetByID(ctx, stored.StateID)
	require.NoError(t, err)
	require.Equal(t, int32(commonv1.STATE_DELETED), deletedState.State)
}

func (s *PropertySuite) TestHistoryOfProperty_ReturnsEveryState() {
	t := s.T()
	ctx, client, dbPool := s.newService(t)

	created, err := client.CreateProperty(ctx, &propertyv1.CreatePropertyRequest{Data: &propertyv1.Property{Name: "House"}})
	require.NoError(t, err)
	propertyID := created.GetData().GetId()

	later := models.PropertyState{PropertyID: propertyID, State: int32(commonv1.STATE_ACTIVE), Name: commonv1.STATE_ACTIVE.String()}
	later.GenID(ctx)
	require.NoError(t, repository.NewPropertyStateRepository(dbPool).Save(ctx, &later))

	history, err := client.HistoryOfProperty(ctx, &propertyv1.HistoryOfPropertyRequest{Id: propertyID})
	require.NoError(t, err)
	var states []commonv1.STATE
	for _, resp := range receiveAll(t, history.Receive, history.Close) {
		for _, item := range resp.GetData() {
			states = append(states, item.GetState())
		}
	}
	require.ElementsMatch(t, []commonv1.STATE{commonv1.STATE_CREATED, commonv1.STATE_ACTIVE}, states)

	missing, err := client.HistoryOfProperty(ctx, &propertyv1.HistoryOfPropertyRequest{Id: "missing"})
	if err == nil {
		_, err = missing.Receive()
		require.NoError(t, missing.Close())
	}
	require.Error(t, err)
	require.False(t, errors.Is(err, io.EOF), "history of an unknown property must fail, not end empty")
}

func (s *PropertySuite) TestStateOfProperty_UnknownIDFails() {
	t := s.T()
	ctx, client, _ := s.newService(t)

	_, err := client.StateOfProperty(ctx, &propertyv1.StateOfPropertyRequest{Id: "does-not-exist"})
	require.Error(t, err)
}

// receiveAll drains a server stream until io.EOF, failing on any other error.
func receiveAll[T any](t *testing.T, receive func() (T, error), closeFn func() error) []T {
	t.Helper()
	defer func() { require.NoError(t, closeFn()) }()
	var out []T
	for {
		msg, err := receive()
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		out = append(out, msg)
	}
}
