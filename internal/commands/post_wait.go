package commands

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/spf13/cobra"
	"github.com/ziyan/mm/internal/client"
	"github.com/ziyan/mm/internal/printer"
)

func init() {
	waitCommand := &cobra.Command{
		Use:   "wait [channel]",
		Short: "Block until a new post arrives in a channel or thread",
		Long: `Block until a new post arrives in a channel (replies included) or, with
--thread, in the thread of the given post. Matching posts are printed and the
command exits 0. It exits 1 when --timeout passes first. Polling uses the REST
API, so it survives dropped connections that would end a websocket stream.`,
		Args: cobra.MaximumNArgs(1),
		PreRunE: func(command *cobra.Command, arguments []string) error {
			return validatePostWaitFlags(command, arguments)
		},
		RunE: postWaitRun,
	}
	waitCommand.Flags().String("thread", "", "Wait for a reply in the thread of this post (root or any reply)")
	waitCommand.Flags().String("since", "", "Count posts created after this time (RFC3339, date, or duration like 30m; default: now)")
	waitCommand.Flags().String("user", "", "Only posts by this username")
	waitCommand.Flags().String("match", "", "Only posts whose message matches this regular expression")
	waitCommand.Flags().Bool("exclude-self", false, "Ignore posts by the logged-in user")
	waitCommand.Flags().Duration("timeout", 0, "Give up after this long (0 waits forever)")
	waitCommand.Flags().Duration("interval", 30*time.Second, "Time between polls")

	for _, child := range rootCommand.Commands() {
		if child.Name() == "post" {
			child.AddCommand(waitCommand)
			break
		}
	}
}

// postWaitFilter selects the posts that end a `post wait`.
type postWaitFilter struct {
	sinceMillis    int64
	rootId         string
	userId         string
	excludeUserId  string
	messagePattern *regexp.Regexp
}

func validatePostWaitFlags(command *cobra.Command, arguments []string) error {
	threadPostId, _ := command.Flags().GetString("thread")
	if (threadPostId == "") == (len(arguments) == 0) {
		return fmt.Errorf("commands: give either a channel or --thread <post-id>, not both")
	}
	interval, _ := command.Flags().GetDuration("interval")
	if interval < time.Second {
		return fmt.Errorf("commands: --interval must be at least 1s")
	}
	timeout, _ := command.Flags().GetDuration("timeout")
	if timeout < 0 {
		return fmt.Errorf("commands: --timeout cannot be negative")
	}
	return nil
}

// selectNewPosts returns the posts in postList that pass filter, oldest first.
// Deleted posts, posts created at or before the cutoff and the thread root are
// skipped; GetPostsSince also returns posts that were only edited.
func selectNewPosts(postList *model.PostList, filter postWaitFilter) []*model.Post {
	var selectedPosts []*model.Post
	for _, post := range postList.Posts {
		if post.DeleteAt != 0 || post.CreateAt <= filter.sinceMillis || post.Id == filter.rootId {
			continue
		}
		if filter.rootId != "" && post.RootId != filter.rootId {
			continue
		}
		if filter.userId != "" && post.UserId != filter.userId {
			continue
		}
		if filter.excludeUserId != "" && post.UserId == filter.excludeUserId {
			continue
		}
		if filter.messagePattern != nil && !filter.messagePattern.MatchString(post.Message) {
			continue
		}
		selectedPosts = append(selectedPosts, post)
	}
	sort.Slice(selectedPosts, func(left, right int) bool {
		return selectedPosts[left].CreateAt < selectedPosts[right].CreateAt
	})
	return selectedPosts
}

func postWaitRun(command *cobra.Command, arguments []string) error {
	apiClient, server, err := client.New()
	if err != nil {
		return err
	}
	ctx := context.Background()

	filter := postWaitFilter{sinceMillis: time.Now().UnixMilli()}
	sinceString, _ := command.Flags().GetString("since")
	if sinceString != "" {
		filter.sinceMillis, err = parseSince(sinceString)
		if err != nil {
			return err
		}
	}

	matchString, _ := command.Flags().GetString("match")
	if matchString != "" {
		filter.messagePattern, err = regexp.Compile(matchString)
		if err != nil {
			return fmt.Errorf("commands: invalid --match: %w", err)
		}
	}

	username, _ := command.Flags().GetString("user")
	if username != "" {
		user, _, err := apiClient.GetUserByUsername(ctx, username, "")
		if err != nil {
			return fmt.Errorf("commands: user %q not found: %w", username, err)
		}
		filter.userId = user.Id
	}

	isExcludingSelf, _ := command.Flags().GetBool("exclude-self")
	if isExcludingSelf {
		currentUser, _, err := apiClient.GetMe(ctx, "")
		if err != nil {
			return fmt.Errorf("commands: getting current user: %w", err)
		}
		filter.excludeUserId = currentUser.Id
	}

	var fetchPosts func() (*model.PostList, error)
	threadPostId, _ := command.Flags().GetString("thread")
	if threadPostId != "" {
		thread, err := resolveThread(ctx, apiClient, threadPostId)
		if err != nil {
			return err
		}
		filter.rootId = thread.RootID
		fetchPosts = func() (*model.PostList, error) {
			postList, _, err := apiClient.GetPostThread(ctx, thread.RootID, "", false)
			return postList, err
		}
	} else {
		teamId, err := resolveTeamId(ctx, command, apiClient, server)
		if err != nil {
			return err
		}
		channelId, err := resolveChannelId(ctx, apiClient, teamId, arguments[0])
		if err != nil {
			return err
		}
		fetchPosts = func() (*model.PostList, error) {
			postList, _, err := apiClient.GetPostsSince(ctx, channelId, filter.sinceMillis, false)
			return postList, err
		}
	}

	timeout, _ := command.Flags().GetDuration("timeout")
	interval, _ := command.Flags().GetDuration("interval")
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}

	for {
		postList, err := fetchPosts()
		if err != nil {
			// A failed poll is retried until the deadline, so a server restart
			// or network blip does not end the wait.
			log.Warningf("polling for posts failed, retrying: %v", err)
		} else if selectedPosts := selectNewPosts(postList, filter); len(selectedPosts) > 0 {
			printWaitedPosts(ctx, apiClient, selectedPosts)
			return nil
		}

		sleepDuration := interval
		if !deadline.IsZero() {
			remainingDuration := time.Until(deadline)
			if remainingDuration <= 0 {
				return fmt.Errorf("commands: no matching post within %s", timeout)
			}
			if remainingDuration < sleepDuration {
				sleepDuration = remainingDuration
			}
		}
		time.Sleep(sleepDuration)
	}
}

func printWaitedPosts(ctx context.Context, apiClient *model.Client4, posts []*model.Post) {
	if printer.JSONOutput {
		printPostsWithUsers(ctx, apiClient, posts)
		return
	}
	users, _ := resolveUsersByIds(ctx, apiClient, collectUserIdsFromPosts(posts))
	userCache := buildUserCache(users)
	for _, post := range posts {
		_, _ = fmt.Fprintln(printer.Stdout, formatPostWithOptions(apiClient, ctx, post, userCache, formatPostOptions{fullId: true}))
	}
}
