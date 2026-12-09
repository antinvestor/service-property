package main

import (
	"context"
	"net/http"

	propertyv1connect "buf.build/gen/go/antinvestor/property/connectrpc/go/v2/v1/propertyv1connect"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/antinvestor/service-property/config"
	"github.com/antinvestor/service-property/service/handlers"
	"github.com/antinvestor/service-property/service/repository"
	"github.com/pitabwire/frame/v3"
	fconfig "github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore"
	connectinterceptors "github.com/pitabwire/frame/v3/security/interceptors/connect"
	"github.com/pitabwire/frame/v3/setup"
	"github.com/pitabwire/util"
)

func main() {
	tmpCtx := context.Background()

	cfg, err := fconfig.LoadWithOIDC[config.PropertyConfig](tmpCtx)
	if err != nil {
		util.Log(tmpCtx).WithError(err).Fatal("could not load config")
	}

	ctx, svc := frame.NewServiceWithContext(tmpCtx,
		frame.WithConfig(&cfg),
		frame.WithDatastore(),
	)
	defer svc.Stop(ctx)
	log := util.Log(ctx)

	svc.Setup().RegisterFunc(setup.NameMigrate, func(ctx context.Context) error {
		return repository.Migrate(ctx, svc.DatastoreManager(), cfg.GetDatabaseMigrationPath())
	})

	// Setup Job only: migrate, then exit.
	if frame.ShouldRunSetup(&cfg) {
		if setupErr := svc.RunSetupForProcess(ctx, &cfg); setupErr != nil {
			log.WithError(setupErr).Fatal("setup plan failed")
		}
		log.Info("setup plan complete, exiting")
		return
	}

	dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
	if dbPool == nil {
		log.Fatal("database pool is not initialised")
	}

	interceptors, err := connectinterceptors.DefaultList(ctx, svc.SecurityManager().GetAuthenticator(ctx))
	if err != nil {
		log.WithError(err).Fatal("could not create default interceptors")
	}

	server := connect.NewServer(interceptors...)
	propertyv1connect.RegisterPropertyServiceHandler(server, &handlers.PropertyServer{DBPool: dbPool})

	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)

	svc.Init(ctx, frame.WithHTTPHandler(mux))

	if err = svc.Run(ctx, ""); err != nil {
		log.WithError(err).Fatal("could not run server")
	}
}
