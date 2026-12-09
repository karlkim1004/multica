package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/spf13/cobra"
)

// Chat commands use the server's session ownership/private-agent gates.
func init() {
	chat := &cobra.Command{Use: "chat", Short: "Manage your chat sessions"}
	list := &cobra.Command{Use: "list", Short: "List your chat sessions", Args: exactArgs(0), RunE: runChatRead}
	get := &cobra.Command{Use: "get <id>", Short: "Get your chat session", Args: exactArgs(1), RunE: runChatRead}
	messages := &cobra.Command{Use: "messages <id>", Short: "Read messages in your chat session", Args: exactArgs(1), RunE: runChatRead}
	for _, c := range []*cobra.Command{list, get, messages} {
		c.Flags().String("output", "json", "Output format: json")
		chat.AddCommand(c)
	}
	chat.AddCommand(newChatCreateCommand(), newChatSendCommand())
	rootCmd.AddCommand(chat)
}
func runChatRead(cmd *cobra.Command, args []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	path := "/api/chat/sessions"
	if len(args) > 0 {
		path += "/" + url.PathEscape(args[0])
		if cmd.Name() == "messages" {
			path += "/messages"
		}
	}
	var result any
	if err := client.GetJSON(ctx, path, &result); err != nil {
		return err
	}
	return cli.PrintJSON(cmd.OutOrStdout(), result)
}

// Creating a session uses the same authenticated workspace and private-agent
// authorization as the web client. No test-auth bypass is supported.
func newChatCreateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "create", Short: "Create a chat session for an agent",
		Args: exactArgs(0), RunE: runChatCreate,
		SilenceUsage: true, SilenceErrors: true,
	}
	cmd.Flags().String("agent-id", "", "Agent UUID in the selected workspace (required)")
	cmd.Flags().String("title", "", "Optional session title")
	cmd.Flags().String("output", "json", "Output format: json")
	return cmd
}

func runChatCreate(cmd *cobra.Command, _ []string) error {
	agentID, _ := cmd.Flags().GetString("agent-id")
	id, err := uuid.Parse(agentID)
	if err != nil || id == uuid.Nil {
		return fmt.Errorf("--agent-id must be a non-zero UUID")
	}
	title, _ := cmd.Flags().GetString("title")
	output, _ := cmd.Flags().GetString("output")
	if output != "json" {
		return fmt.Errorf("--output must be json")
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result any
	if err := client.PostJSON(ctx, "/api/chat/sessions", map[string]string{
		"agent_id": id.String(), "title": title,
	}, &result); err != nil {
		return err
	}
	return cli.PrintJSON(cmd.OutOrStdout(), result)
}

func newChatSendCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "send <session-id>", Short: "Send a message to an existing chat session (starts agent work)",
		Args: exactArgs(1), RunE: runChatSend,
		SilenceUsage: true, SilenceErrors: true,
	}
	cmd.Flags().String("content-file", "", "Read message content from a UTF-8 file")
	cmd.Flags().String("output", "json", "Output format: json")
	return cmd
}

func runChatSend(cmd *cobra.Command, args []string) error {
	path, err := cmd.Flags().GetString("content-file")
	if err != nil {
		return err
	}
	if path == "" {
		return fmt.Errorf("--content-file is required")
	}
	output, err := cmd.Flags().GetString("output")
	if err != nil {
		return err
	}
	if output != "json" {
		return fmt.Errorf("--output must be json")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read --content-file: %w", err)
	}
	if strings.TrimSpace(string(content)) == "" {
		return fmt.Errorf("content is required")
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result any
	if err := client.PostJSON(ctx, "/api/chat/sessions/"+url.PathEscape(args[0])+"/messages", map[string]string{"content": string(content)}, &result); err != nil {
		return err
	}
	return cli.PrintJSON(cmd.OutOrStdout(), result)
}
