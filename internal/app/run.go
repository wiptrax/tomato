package app

import (
	"context"
	"fmt"

	"golang.org/x/sync/errgroup"
)

func (a *App) Run(ctx context.Context) error {
	switch a.Config.App.Mode {
	case "api":
		return a.RunAPI(ctx)

	case "worker":
		return a.RunWorker(ctx)

	case "all":
		return a.RunAll(ctx)

	default:
		return fmt.Errorf(
			"unsupported application mode: %s",
			a.Config.App.Mode,
		)
	}
}

func (a *App) RunAll(ctx context.Context) error {
	group, groupCtx := errgroup.WithContext(ctx)

	group.Go(func() error {
		return a.RunAPI(groupCtx)
	})

	group.Go(func() error {
		return a.RunWorker(groupCtx)
	})

	return group.Wait()
}
