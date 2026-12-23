package cli

import (
	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/jobinstance"
	"github.com/spf13/cobra"
)

func (a *app) lakehouseCommand() *cobra.Command {
	jobCommands := jobs.NewCommand(a.lakehouseSession, &a.prompter)
	jobCommands.AddCommand(
		jobinstance.NewExecuteCommand(a.lakehouseSession),
		jobinstance.NewCommand(a.lakehouseSession, &a.prompter, &a.writer),
	)
	return lakehouse.NewCommand(jobCommands)
}

func (a *app) lakehouseSession(cmd *cobra.Command) (lakehouse.Session, error) {
	profile, err := a.selectedProfile()
	if err != nil {
		return lakehouse.Session{}, err
	}
	apiProfile, token, err := a.prepareAPIRequest(cmd, profile)
	if err != nil {
		return lakehouse.Session{ProfileName: profile.name}, err
	}
	client := api.LakehouseClient{
		Profile:   apiProfile,
		Token:     token,
		LookupEnv: a.options.LookupEnv,
		Transport: a.options.Transport,
	}
	return lakehouse.Session{
		ProfileName: profile.name,
		Client:      client,
		Output:      &a.writer,
	}, nil
}
