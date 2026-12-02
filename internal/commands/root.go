package commands

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	mmlog "github.com/ziyan/mm/internal/logging"
	"github.com/ziyan/mm/internal/printer"
	"github.com/ziyan/mm/internal/version"
)

var rootCommand = &cobra.Command{
	Use:     "mm",
	Short:   "Mattermost CLI client",
	Long:    "A full-featured command-line client for Mattermost.",
	Version: version.Version(),
	PersistentPreRun: func(command *cobra.Command, arguments []string) {
		jsonFlag, _ := command.Flags().GetBool("json")
		printer.JSONOutput = jsonFlag

		logLevel, _ := command.Flags().GetString("log-level")
		mmlog.Setup(logLevel)
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	rootCommand.PersistentFlags().Bool("json", false, "Output in JSON format")
	rootCommand.PersistentFlags().String("token", "", "Override access token")
	rootCommand.PersistentFlags().String("server", "", "Override server URL")
	rootCommand.PersistentFlags().StringP("team", "T", "", "Override active team (by name)")
	rootCommand.PersistentFlags().StringP("log-level", "l", "WARNING", "Log level (DEBUG, INFO, WARNING, ERROR, CRITICAL)")

	// Override default version template to include commit
	rootCommand.SetVersionTemplate(fmt.Sprintf("mm version %s (commit %s)\n", version.Version(), version.Commit()))
}

func Execute() error {
	return rootCommand.Execute()
}

// ExitCodeTimeout is the exit status of a command that gave up waiting. It is
// the one timeout(1) uses, so that a script can tell "nothing arrived in time"
// from a failure.
const ExitCodeTimeout = 124

// exitCodeError is an error that asks for an exit status other than 1.
type exitCodeError struct {
	exitCode int
	cause    error
}

func (self *exitCodeError) Error() string {
	return self.cause.Error()
}

func (self *exitCodeError) Unwrap() error {
	return self.cause
}

// ExitCode returns the exit status for an error that Execute returned.
func ExitCode(err error) int {
	if exitCodeErr, isExitCodeError := errors.AsType[*exitCodeError](err); isExitCodeError {
		return exitCodeErr.exitCode
	}
	return 1
}
