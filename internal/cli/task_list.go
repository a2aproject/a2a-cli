// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/a2aproject/a2a-cli/internal/clierr"
	"github.com/a2aproject/a2a-cli/internal/flagparse"
	"github.com/a2aproject/a2a-go/v2/a2a"
)

func newTaskListCmd(cfg *globalConfig) *cobra.Command {
	var (
		contextID       string
		legacyContextID string
		status          string
		limit           int
		pageToken       string
		history         int
		since           string
		withArtifacts   bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List tasks",
		Example: `  a2a task list -a https://agent.example.com
  a2a task list -a https://agent.example.com --status input-required
  a2a task list -a https://agent.example.com --context-id <context-id> --limit 20`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectEmptyIDs(cmd); err != nil {
				return err
			}
			if cmd.Flags().Changed("context") {
				contextID = legacyContextID
			}
			req := &a2a.ListTasksRequest{
				Tenant:           cfg.tenant,
				ContextID:        contextID,
				PageSize:         limit,
				PageToken:        pageToken,
				IncludeArtifacts: withArtifacts,
			}
			if status != "" {
				s, err := flagparse.TaskState(status)
				if err != nil {
					return clierr.Usage(fmt.Sprintf("invalid --status: %v", err))
				}
				req.Status = s
			}
			if cmd.Flags().Changed("history") {
				req.HistoryLength = &history
			}
			if since != "" {
				t, err := time.Parse(time.RFC3339, since)
				if err != nil {
					return clierr.Usage(fmt.Sprintf("parsing --since: %v", err))
				}
				req.StatusTimestampAfter = &t
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), cfg.timeout)
			defer cancel()
			ctx = withServiceParams(ctx, cfg)

			client, err := newAgentClient(ctx, cfg)
			if err != nil {
				return fmt.Errorf("failed to create a client: %w", err)
			}
			defer destroyClient(cfg, client)

			resp, err := client.ListTasks(ctx, req)
			if err != nil {
				return fmt.Errorf("failed to list tasks: %w", err)
			}

			if err := cfg.PrintTaskList(resp); err != nil {
				return fmt.Errorf("failed to print task list: %w", err)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&contextID, "context-id", "", "Filter by context ID")
	// --context was the flag's name before it matched --context-id on send and chat.
	// It has its own variable: Bind may fill --context-id from A2ACLI_CONTEXT_ID,
	// and that must not override a --context given on the command line.
	f.StringVar(&legacyContextID, "context", "", "Filter by context ID")
	_ = f.MarkDeprecated("context", "use --context-id instead")
	f.StringVar(&status, "status", "", "Filter by task state")
	f.IntVar(&limit, "limit", 0, "Page size")
	f.StringVar(&pageToken, "page-token", "", "Pagination token")
	f.IntVar(&history, "history", 0, "Include up to n history messages per task")
	f.StringVar(&since, "since", "", "Only tasks with status updates after this timestamp (RFC 3339)")
	f.BoolVar(&withArtifacts, "with-artifacts", false, "Include artifacts in the response")

	return agentCall(cmd)
}
