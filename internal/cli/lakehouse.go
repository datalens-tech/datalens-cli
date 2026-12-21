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
	client, err := a.apiClient(cmd, profile)
	if err != nil {
		return lakehouse.Session{ProfileName: profile.name}, err
	}
	return lakehouse.Session{
		ProfileName: profile.name,
		Client:      api.LakehouseClient{Client: client},
		Output:      &a.writer,
		LogColor:    a.options.LookupEnv("NO_COLOR") == "" && a.options.LookupEnv("TERM") != "dumb",
	}, nil
}
