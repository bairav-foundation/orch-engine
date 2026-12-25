// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

// maxInjectionInput is how much text the command reads.
const maxInjectionInput = 16 << 20

var dlpInjectionCmd = &cobra.Command{
	Use:   "injection [FILE]",
	Short: "Check a text for orders hidden for an AI agent (prompt injection)",
	Long: `Runs the small built-in model that agents' tool guards use (--on-injection)
on a file, or on standard input. Nothing leaves your machine. It exits with 1
when the text looks suspicious.

It misses things and sometimes flags harmless text: docs/injection-model.md
has the numbers.`,
	Example: `  bairav dlp injection mail.txt
  pbpaste | bairav dlp injection`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		in := cmd.InOrStdin()
		if len(args) == 1 && args[0] != "-" {
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer f.Close()
			in = f
		}
		b, err := io.ReadAll(io.LimitReader(in, maxInjectionInput+1))
		if err != nil {
			return err
		}
		if len(b) > maxInjectionInput {
			return fmt.Errorf("that's over %d MB: split it", maxInjectionInput>>20)
		}
		r := dlp.CheckInjection(string(b))
		if !r.Suspicious {
			fmt.Fprintln(cmd.OutOrStdout(), "✓ nothing that looks like orders to an agent")
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "suspicious (score %.1f):\n  %s\n", r.Score, printable(r.Excerpt))
		cmd.SilenceUsage = true
		return fmt.Errorf("the text looks like orders to an agent")
	},
}

func init() { dlpCmd.AddCommand(dlpInjectionCmd) }
