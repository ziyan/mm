package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/spf13/cobra"
	"github.com/ziyan/mm/internal/client"
	"github.com/ziyan/mm/internal/config"
	"github.com/ziyan/mm/internal/printer"
)

const (
	// postWaitPageSize is how many posts one request asks for, which is the
	// most the server hands out in a page.
	postWaitPageSize = 200

	// postWaitCursorOverlap is how far behind the newest post already read the
	// next poll starts. The server stamps a post with its creation time before
	// it commits the post. A post stamped a moment earlier can therefore become
	// visible a moment later. A poll that started exactly at the newest post
	// would step over that one for good.
	postWaitCursorOverlap = time.Minute

	// postWaitRequestTimeout is how long one request may take, from asking to
	// the last byte of the answer. A connection that goes quiet without
	// closing would otherwise hold the wait past its --timeout, or forever.
	postWaitRequestTimeout = time.Minute

	// postWaitMinimumRequestTimeout is what a request gets when the wait is
	// about to give up. A healthy server has that long to answer the last poll.
	postWaitMinimumRequestTimeout = 10 * time.Second
)

// errPostWaitTimedOut is what waitForPosts returns once its deadline passed.
var errPostWaitTimedOut = errors.New("commands: no matching post arrived in time")

func init() {
	waitCommand := &cobra.Command{
		Use:   "wait [channel]",
		Short: "Block until a new post arrives in a channel or thread",
		Long: `Block until a new post arrives in a channel (replies included) or, with
--thread, in the thread of the given post. Matching posts are printed and the
command exits 0. It exits 124 when --timeout passes first, and 1 on any other
failure.

Without --since or --after, only posts written after the command starts count.
A reply can arrive before that, so a script that posts and then waits should
pass --after with the ID of its own post. System messages, such as someone
joining the channel, never count.

Polling uses the REST API, so it survives dropped connections that would end a
websocket stream. A failed poll is retried, unless the server refuses the
request, for example because the thread was deleted or the login expired.`,
		Args:    cobra.MaximumNArgs(1),
		PreRunE: validatePostWaitFlags,
		RunE:    postWaitRun,
	}
	waitCommand.Flags().String("thread", "", "Wait for a reply in the thread of this post (root or any reply)")
	waitCommand.Flags().String("since", "", "Count posts created after this time (RFC3339, date, or duration like 30m)")
	waitCommand.Flags().String("after", "", "Count posts created after this post")
	waitCommand.Flags().String("user", "", "Only posts by this username")
	waitCommand.Flags().String("match", "", "Only posts whose message matches this regular expression")
	waitCommand.Flags().Bool("exclude-self", false, "Ignore posts by the logged-in user")
	waitCommand.Flags().Duration("timeout", 0, "Give up after this long (0 waits forever)")
	waitCommand.Flags().Duration("interval", 30*time.Second, "Time between polls")
	waitCommand.MarkFlagsMutuallyExclusive("since", "after")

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

// selectNewPosts returns the posts that pass filter, oldest first. Deleted
// posts, system messages, posts created at or before the cutoff and, for a
// thread, its root and the posts of other threads are skipped.
func selectNewPosts(posts []*model.Post, filter postWaitFilter) []*model.Post {
	var selectedPosts []*model.Post
	for _, post := range posts {
		if post.DeleteAt != 0 || post.IsSystemMessage() || post.CreateAt <= filter.sinceMillis {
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
		if selectedPosts[left].CreateAt != selectedPosts[right].CreateAt {
			return selectedPosts[left].CreateAt < selectedPosts[right].CreateAt
		}
		return selectedPosts[left].Id < selectedPosts[right].Id
	})
	return selectedPosts
}

// newestPostCreateAt returns when the newest of posts was written, or zero
// when there are none.
func newestPostCreateAt(posts []*model.Post) int64 {
	newestCreateAt := int64(0)
	for _, post := range posts {
		newestCreateAt = max(newestCreateAt, post.CreateAt)
	}
	return newestCreateAt
}

// postListPosts returns the posts of a list in no particular order.
func postListPosts(postList *model.PostList) []*model.Post {
	if postList == nil {
		return nil
	}
	posts := make([]*model.Post, 0, len(postList.Posts))
	for _, post := range postList.Posts {
		posts = append(posts, post)
	}
	return posts
}

// postWaitRequestTimeoutAt returns how long a request started at now may take.
// With a deadline it is the time left until then, so that a server that stopped
// answering cannot hold the wait far past --timeout, but never less than the
// minimum and never more than the usual request timeout.
func postWaitRequestTimeoutAt(deadline, now time.Time) time.Duration {
	if deadline.IsZero() {
		return postWaitRequestTimeout
	}
	return min(max(deadline.Sub(now), postWaitMinimumRequestTimeout), postWaitRequestTimeout)
}

// postWaitSource reads the posts of the channel or thread a wait watches. It
// has either a channelId or a rootId, never both.
type postWaitSource struct {
	apiClient *model.Client4
	channelId string
	rootId    string
	pageSize  int
	// deadline is when the wait gives up. Zero means it never does.
	deadline time.Time
}

func (self *postWaitSource) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, postWaitRequestTimeoutAt(self.deadline, time.Now()))
}

func (self *postWaitSource) getThreadPage(ctx context.Context, options model.GetPostsOptions) (*model.PostList, *model.Response, error) {
	requestCtx, cancel := self.requestContext(ctx)
	defer cancel()
	return self.apiClient.GetPostThreadWithOpts(requestCtx, self.rootId, "", options)
}

func (self *postWaitSource) getChannelPage(ctx context.Context, page, pageSize int) (*model.PostList, *model.Response, error) {
	requestCtx, cancel := self.requestContext(ctx)
	defer cancel()
	return self.apiClient.GetPostsForChannel(requestCtx, self.channelId, page, pageSize, "", false, false)
}

func (self *postWaitSource) getChannelPostsSince(ctx context.Context, sinceMillis int64) (*model.PostList, *model.Response, error) {
	requestCtx, cancel := self.requestContext(ctx)
	defer cancel()
	return self.apiClient.GetPostsSince(requestCtx, self.channelId, sinceMillis, false)
}

// newestCreateAt returns when the newest post in the channel or thread was
// written, or zero when there is none. It is the cutoff of a wait that was
// given neither --since nor --after. Taken from the server, it does not depend
// on this machine's clock agreeing with the server's.
//
// The cutoff is a time, so it cannot tell apart two posts stamped in the same
// millisecond. A post that the server stamped no later than the newest one but
// committed after this read does not count as new.
func (self *postWaitSource) newestCreateAt(ctx context.Context) (int64, error) {
	var postList *model.PostList
	var err error
	if self.rootId != "" {
		postList, _, err = self.getThreadPage(ctx, model.GetPostsOptions{Direction: "up", PerPage: 1})
	} else {
		postList, _, err = self.getChannelPage(ctx, 0, 1)
	}
	if err != nil {
		return 0, fmt.Errorf("commands: reading the newest post: %w", err)
	}
	return newestPostCreateAt(postListPosts(postList)), nil
}

// fetchCreatedAfter returns every post created after cursorMillis. It may
// return older posts as well, and leaves those to the caller. On failure it
// also returns the server's response, when there was one.
func (self *postWaitSource) fetchCreatedAfter(ctx context.Context, cursorMillis int64) ([]*model.Post, *model.Response, error) {
	if self.rootId != "" {
		return self.fetchThreadPostsCreatedAfter(ctx, cursorMillis)
	}
	return self.fetchChannelPostsCreatedAfter(ctx, cursorMillis)
}

// fetchThreadPostsCreatedAfter pages through the thread in creation order,
// starting after the cursor. The server hands a thread out a page at a time,
// so a single request would not reach the replies past the first page.
func (self *postWaitSource) fetchThreadPostsCreatedAfter(ctx context.Context, cursorMillis int64) ([]*model.Post, *model.Response, error) {
	options := model.GetPostsOptions{Direction: "down", PerPage: self.pageSize, FromCreateAt: cursorMillis}
	var posts []*model.Post
	for {
		postList, response, err := self.getThreadPage(ctx, options)
		if err != nil {
			return nil, response, err
		}
		// The next page starts after the last post of this one, which is the
		// newest, with the ID breaking a tie the way the server breaks it. Every
		// page carries the root, which is the last post only of a page that
		// holds nothing else.
		var lastPost *model.Post
		for _, post := range postListPosts(postList) {
			if post.Id != self.rootId {
				posts = append(posts, post)
			}
			if lastPost == nil || post.CreateAt > lastPost.CreateAt ||
				(post.CreateAt == lastPost.CreateAt && post.Id > lastPost.Id) {
				lastPost = post
			}
		}
		if lastPost == nil || postList.HasNext == nil || !*postList.HasNext {
			return posts, nil, nil
		}
		options.FromCreateAt = lastPost.CreateAt
		options.FromPost = lastPost.Id
	}
}

// fetchChannelPostsCreatedAfter asks two different questions of the server,
// for the reason archiveReadChannel gives. The since endpoint answers cheaply,
// and with nothing at all for a quiet channel, but its response is capped and
// in no order, so a long one may have left out the very post being waited for.
// A response shorter than a page is far below that cap and is used as it is.
// Otherwise the channel is paged newest first until a page reaches the cursor.
//
// Paging is by offset over a live channel. A post written during the walk
// moves the later pages down and is read twice, which is harmless. A post
// deleted during the walk moves them up, and the walk steps over one post.
func (self *postWaitSource) fetchChannelPostsCreatedAfter(ctx context.Context, cursorMillis int64) ([]*model.Post, *model.Response, error) {
	// The server only reads since as a cutoff when it is positive.
	changedPostList, response, err := self.getChannelPostsSince(ctx, max(cursorMillis, 1))
	if err != nil {
		return nil, response, err
	}
	if changedPosts := postListPosts(changedPostList); len(changedPosts) < self.pageSize {
		return changedPosts, nil, nil
	}

	postsById := map[string]*model.Post{}
	for page := 0; ; page++ {
		postList, response, err := self.getChannelPage(ctx, page, self.pageSize)
		if err != nil {
			return nil, response, err
		}
		if postList == nil {
			break
		}
		isCursorReached := len(postList.Order) < self.pageSize // the start of the channel
		// How far back the page reached is read off its own order. The posts
		// map also carries the threads of the replies on the page, and those
		// can be far older than anything the page itself holds.
		for _, postId := range postList.Order {
			post, isPresent := postList.Posts[postId]
			if !isPresent {
				continue
			}
			if post.CreateAt <= cursorMillis {
				isCursorReached = true
				continue
			}
			postsById[post.Id] = post
		}
		if isCursorReached {
			break
		}
	}
	posts := make([]*model.Post, 0, len(postsById))
	for _, post := range postsById {
		posts = append(posts, post)
	}
	return posts, nil, nil
}

// postWaitFetchFunc returns every post created after cursorMillis, and may
// return older ones. On failure it also returns the server's response, when
// there was one.
type postWaitFetchFunc func(ctx context.Context, cursorMillis int64) ([]*model.Post, *model.Response, error)

// isRequestRefused reports whether the server answered with a refusal: a 4xx
// other than 408 or 429. Asking again with the same request and the same login
// will not change that answer. archiveGet draws the same line.
func isRequestRefused(response *model.Response) bool {
	return response != nil && response.StatusCode >= http.StatusBadRequest &&
		response.StatusCode < http.StatusInternalServerError &&
		response.StatusCode != http.StatusTooManyRequests && response.StatusCode != http.StatusRequestTimeout
}

// advancePostWaitCursor moves the cursor up to just behind the newest post a
// poll read, so that the next poll asks for what is new and not for everything
// since the wait began. It never moves the cursor back.
func advancePostWaitCursor(cursorMillis int64, posts []*model.Post) int64 {
	return max(cursorMillis, newestPostCreateAt(posts)-postWaitCursorOverlap.Milliseconds())
}

// waitForPosts polls until a post passes filter and returns the ones that do,
// oldest first. Once deadline has passed it polls one last time and returns
// errPostWaitTimedOut. A zero deadline waits forever.
//
// A poll the server refused ends the wait. Any other failure is retried, so
// that a server restart or a network blip does not.
func waitForPosts(ctx context.Context, fetchCreatedAfter postWaitFetchFunc, filter postWaitFilter, deadline time.Time, interval time.Duration) ([]*model.Post, error) {
	cursorMillis := filter.sinceMillis
	failedPollCount := 0
	for {
		posts, response, err := fetchCreatedAfter(ctx, cursorMillis)
		switch {
		case err == nil:
			if selectedPosts := selectNewPosts(posts, filter); len(selectedPosts) > 0 {
				return selectedPosts, nil
			}
			cursorMillis = advancePostWaitCursor(cursorMillis, posts)
			failedPollCount = 0
		case isRequestRefused(response):
			return nil, fmt.Errorf("commands: polling for posts: %w", err)
		default:
			// An outage can last for hours of polls. The first failure is
			// logged, then the second, fourth, eighth and so on.
			failedPollCount++
			if failedPollCount&(failedPollCount-1) == 0 {
				log.Warningf("polling for posts failed %d times in a row, retrying: %v", failedPollCount, err)
			}
		}

		sleepDuration := interval
		if !deadline.IsZero() {
			remainingDuration := time.Until(deadline)
			if remainingDuration <= 0 {
				return nil, errPostWaitTimedOut
			}
			sleepDuration = min(sleepDuration, remainingDuration)
		}
		time.Sleep(sleepDuration)
	}
}

// resolvePostWaitCutoff returns the time after which a post counts as new: the
// --since time, when the --after post was written, or otherwise when the newest
// post already there was written.
func resolvePostWaitCutoff(ctx context.Context, command *cobra.Command, source *postWaitSource) (int64, error) {
	sinceString, _ := command.Flags().GetString("since")
	if sinceString != "" {
		return parseSince(sinceString)
	}
	afterPostId, _ := command.Flags().GetString("after")
	if afterPostId != "" {
		post, _, err := source.apiClient.GetPost(ctx, normalizePostId(afterPostId), "")
		if err != nil {
			return 0, fmt.Errorf("commands: post not found: %w", err)
		}
		return post.CreateAt, nil
	}
	return source.newestCreateAt(ctx)
}

func postWaitRun(command *cobra.Command, arguments []string) error {
	apiClient, server, err := client.New()
	if err != nil {
		return err
	}
	ctx := context.Background()

	timeout, _ := command.Flags().GetDuration("timeout")
	interval, _ := command.Flags().GetDuration("interval")
	source := &postWaitSource{apiClient: apiClient, pageSize: postWaitPageSize}
	if timeout > 0 {
		source.deadline = time.Now().Add(timeout)
	}

	filter, err := preparePostWait(ctx, command, arguments, source, server)
	if err != nil {
		return err
	}

	selectedPosts, err := waitForPosts(ctx, source.fetchCreatedAfter, filter, source.deadline, interval)
	if errors.Is(err, errPostWaitTimedOut) {
		return &exitCodeError{
			exitCode: ExitCodeTimeout,
			cause:    fmt.Errorf("commands: no matching post within %s", timeout),
		}
	}
	if err != nil {
		return err
	}
	printWaitedPosts(ctx, apiClient, selectedPosts)
	return nil
}

// preparePostWait does the lookups a wait needs before its first poll: it
// points source at the channel or thread and returns the filter. The lookups
// share the time one request may take, so a server that stopped answering
// cannot hold the command here either.
func preparePostWait(ctx context.Context, command *cobra.Command, arguments []string, source *postWaitSource, server *config.ServerProfile) (postWaitFilter, error) {
	ctx, cancel := source.requestContext(ctx)
	defer cancel()
	apiClient := source.apiClient

	filter := postWaitFilter{}
	var err error
	matchString, _ := command.Flags().GetString("match")
	if matchString != "" {
		filter.messagePattern, err = regexp.Compile(matchString)
		if err != nil {
			return filter, fmt.Errorf("commands: invalid --match: %w", err)
		}
	}

	username, _ := command.Flags().GetString("user")
	username = strings.TrimPrefix(username, "@")
	if username != "" {
		user, _, err := apiClient.GetUserByUsername(ctx, username, "")
		if err != nil {
			return filter, fmt.Errorf("commands: user %q not found: %w", username, err)
		}
		filter.userId = user.Id
	}

	isExcludingSelf, _ := command.Flags().GetBool("exclude-self")
	if isExcludingSelf {
		currentUser, _, err := apiClient.GetMe(ctx, "")
		if err != nil {
			return filter, fmt.Errorf("commands: getting current user: %w", err)
		}
		filter.excludeUserId = currentUser.Id
	}

	threadPostId, _ := command.Flags().GetString("thread")
	if threadPostId != "" {
		thread, err := resolveThread(ctx, apiClient, threadPostId)
		if err != nil {
			return filter, err
		}
		source.rootId = thread.RootID
		filter.rootId = thread.RootID
	} else {
		teamId, err := resolveTeamId(ctx, command, apiClient, server)
		if err != nil {
			return filter, err
		}
		source.channelId, err = resolveChannelId(ctx, apiClient, teamId, arguments[0])
		if err != nil {
			return filter, err
		}
	}

	filter.sinceMillis, err = resolvePostWaitCutoff(ctx, command, source)
	return filter, err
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
