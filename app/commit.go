package app

import abci "github.com/cometbft/cometbft/abci/types"

// Commit commits the block as BaseApp does and tells the query store when the
// latest height is in flux, so that queries need not derive it from the hash of
// every store. The commit itself, its result and the AppHash are BaseApp's.
func (app *App) Commit() (*abci.ResponseCommit, error) {
	if app.queryStore == nil {
		return app.App.Commit()
	}
	app.queryStore.CommitStarted()
	res, err := app.App.Commit()
	if err == nil {
		app.queryStore.CommitDone()
	}
	return res, err
}
