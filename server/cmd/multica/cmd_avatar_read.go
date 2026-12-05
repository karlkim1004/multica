package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/spf13/cobra"
)

// maxAvatarBytes caps one avatar download; avatars are small profile images.
const maxAvatarBytes = 5 << 20

var avatarSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func init() {
	avatar := &cobra.Command{Use: "avatar", Short: "Read avatar images of the current workspace"}
	get := &cobra.Command{
		Use:   "get <upload-path>",
		Short: "Write one avatar image (an avatar_url under /uploads/workspaces/<current workspace>/) to stdout",
		Args:  exactArgs(1),
		RunE:  runAvatarGet,
	}
	avatar.AddCommand(get)
	rootCmd.AddCommand(avatar)
}

// validAvatarPath accepts only plain upload paths of the given workspace, so the
// command cannot be used as a generic authenticated GET.
func validAvatarPath(path, workspaceID string) bool {
	prefix := "/uploads/workspaces/" + workspaceID + "/"
	if workspaceID == "" || len(path) > 300 || !strings.HasPrefix(path, prefix) {
		return false
	}
	for _, seg := range strings.Split(strings.TrimPrefix(path, prefix), "/") {
		if seg == "." || seg == ".." || !avatarSegment.MatchString(seg) {
			return false
		}
	}
	return true
}

func runAvatarGet(cmd *cobra.Command, args []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}
	if !validAvatarPath(args[0], workspaceID) {
		return fmt.Errorf("invalid avatar path")
	}
	ctx, cancel := context.WithTimeout(context.Background(), cli.AtLeastAPITimeout(30*time.Second))
	defer cancel()
	data, err := client.DownloadFile(ctx, args[0])
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxAvatarBytes || !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return fmt.Errorf("avatar is not an image")
	}
	_, err = cmd.OutOrStdout().Write(data)
	return err
}
