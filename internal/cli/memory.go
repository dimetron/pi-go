package cli

import (
	"github.com/spf13/cobra"
)

func newMemoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Manage the MemPalace memory system",
		Long: `Commands for managing the MemPalace memory system: initialize palace
databases, mine content into them, search, and view palace status.`,
	}

	cmd.AddCommand(newMemoryInitCmd())
	cmd.AddCommand(newMemoryStatusCmd())
	cmd.AddCommand(newMemoryMineCmd())
	cmd.AddCommand(newMemorySearchCmd())
	cmd.AddCommand(newMemoryKGCmd())
	cmd.AddCommand(newMemoryWakeUpCmd())
	cmd.AddCommand(newMemoryRecentCmd())
	cmd.AddCommand(newMemoryClearCmd())

	return cmd
}
