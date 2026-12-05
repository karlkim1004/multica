package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/spf13/cobra"
)

type personalIdentity struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type personalInboxItem struct {
	ID            string  `json:"id"`
	WorkspaceID   string  `json:"workspace_id"`
	RecipientType string  `json:"recipient_type"`
	RecipientID   string  `json:"recipient_id"`
	Type          string  `json:"type"`
	Severity      string  `json:"severity"`
	IssueID       *string `json:"issue_id"`
	Title         string  `json:"title"`
	Read          bool    `json:"read"`
	Archived      bool    `json:"archived"`
	CreatedAt     string  `json:"created_at"`
	// Preview fields the inbox list renders for the recipient's own notifications.
	Body        *string         `json:"body"`
	IssueStatus *string         `json:"issue_status"`
	ActorType   *string         `json:"actor_type"`
	ActorID     *string         `json:"actor_id"`
	Details     json.RawMessage `json:"details"`
}
type personalIssue struct {
	ID           string `json:"id"`
	WorkspaceID  string `json:"workspace_id"`
	Identifier   string `json:"identifier"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	Priority     string `json:"priority"`
	AssigneeType string `json:"assignee_type"`
	AssigneeID   string `json:"assignee_id"`
	UpdatedAt    string `json:"updated_at"`
	// Card preview text for the user's own assigned issues.
	Description *string `json:"description"`
}
type personalIssuePage struct {
	Issues  []personalIssue `json:"issues"`
	Total   int             `json:"total"`
	Limit   int             `json:"limit"`
	Offset  int             `json:"offset"`
	HasMore bool            `json:"has_more"`
}

func init() {
	inbox := &cobra.Command{Use: "inbox", Short: "Read your notifications"}
	list := &cobra.Command{Use: "list", Short: "List your active notifications", Args: exactArgs(0), RunE: runPersonalRead}
	identity := &cobra.Command{Use: "identity", Short: "Show current authenticated user ID and name", Args: exactArgs(0), RunE: runPersonalRead}
	mine := &cobra.Command{Use: "mine", Short: "List issues directly assigned to you", Args: exactArgs(0), RunE: runPersonalRead}
	for _, c := range []*cobra.Command{list, identity, mine} {
		c.Flags().String("output", "json", "Output format: json")
	}
	mine.Flags().Int("limit", 50, "Maximum issues per page (1–100)")
	mine.Flags().Int("offset", 0, "Issue page offset")
	inbox.AddCommand(list)
	rootCmd.AddCommand(inbox)
	userCmd.AddCommand(identity)
	issueCmd.AddCommand(mine)
}

func runPersonalRead(cmd *cobra.Command, _ []string) error {
	output, _ := cmd.Flags().GetString("output")
	if output != "json" {
		return fmt.Errorf("--output must be json")
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if cmd.Name() != "identity" {
		if _, err := requireWorkspaceID(cmd); err != nil {
			return err
		}
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var me personalIdentity
	if err := client.GetJSON(ctx, "/api/me", &me); err != nil {
		return err
	}
	if _, err := uuid.Parse(me.ID); err != nil || me.ID == uuid.Nil.String() {
		return fmt.Errorf("invalid authenticated user ID")
	}
	switch cmd.Name() {
	case "identity":
		return cli.PrintJSON(cmd.OutOrStdout(), me)
	case "list":
		items := make([]personalInboxItem, 0)
		if err := client.GetJSON(ctx, "/api/inbox", &items); err != nil {
			return err
		}
		if items == nil {
			return fmt.Errorf("invalid inbox response")
		}
		for _, item := range items {
			if item.WorkspaceID != client.WorkspaceID || item.RecipientType != "member" || item.RecipientID != me.ID || item.Archived || item.ID == "" {
				return fmt.Errorf("invalid inbox scope")
			}
		}
		return cli.PrintJSON(cmd.OutOrStdout(), items)
	case "mine":
		limit, _ := cmd.Flags().GetInt("limit")
		offset, _ := cmd.Flags().GetInt("offset")
		if limit < 1 || limit > 100 || offset < 0 {
			return fmt.Errorf("invalid pagination")
		}
		params := url.Values{"assignee_id": {me.ID}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
		var page personalIssuePage
		if err := client.GetJSON(ctx, "/api/issues?"+params.Encode(), &page); err != nil {
			return err
		}
		if page.Issues == nil {
			return fmt.Errorf("invalid issue response")
		}
		for _, item := range page.Issues {
			if item.WorkspaceID != client.WorkspaceID || item.AssigneeType != "member" || item.AssigneeID != me.ID || item.ID == "" {
				return fmt.Errorf("invalid issue scope")
			}
		}
		page.Limit = limit
		page.Offset = offset
		page.HasMore = offset+len(page.Issues) < page.Total
		return cli.PrintJSON(cmd.OutOrStdout(), page)
	default:
		return fmt.Errorf("unsupported personal read command")
	}
}
