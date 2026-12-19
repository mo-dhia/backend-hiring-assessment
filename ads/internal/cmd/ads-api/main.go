package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"

	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/postgres"
	adshttp "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/http"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/httpserver"
	usersclient "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg"
	usersapi "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg/api"
)

func main() {
	// The supplied user client has no transport option. Set the process
	// limits once, before starting any clients in the ads executable.
	http.DefaultTransport = identityTransport(http.DefaultTransport)
	if err := run(httpserver.Run); err != nil {
		slog.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run(serve func(context.Context, string, http.Handler) error) error {
	ctx := context.Background()
	cfg := Load()

	adDAO, err := postgres.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer func() {
		if err := adDAO.Close(); err != nil {
			slog.Error("unable to close the database", "error", err)
		}
	}()

	return serve(ctx, cfg.HTTPAddr, cfg.router(adDAO))
}

func (cfg Config) router(store adsdao.DAO) http.Handler {
	users := usersapi.NewClient(cfg.IdentityURL, identityTimeout(cfg.IdentityTimeout))
	return newRouter(store, users, slog.Default())
}

func newRouter(adDAO adsdao.DAO, users usersclient.UserClient, logger *slog.Logger) http.Handler {
	return adshttp.NewRouter(adshttp.Usecases{
		CreateAd:  usecase.NewCreateAdFunc(adDAO),
		ImportAds: usecase.NewImportAdsFunc(adDAO, logger),
		GetAd:     usecase.NewGetAdByIDFunc(adDAO, users, logger),
		DeleteAd:  usecase.NewDeleteAdByIDFunc(adDAO),
		ListAds:   usecase.NewListAdsFunc(adDAO),
	})
}
