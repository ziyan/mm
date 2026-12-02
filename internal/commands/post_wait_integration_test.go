package commands

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/ziyan/mm/internal/client"
)

// newIntegrationPostWaitClient returns an API client for the test server and
// the ID of the town-square channel.
func newIntegrationPostWaitClient(t *testing.T) (*model.Client4, string) {
	t.Helper()
	apiClient, server, err := client.New()
	if err != nil {
		t.Fatalf("client.New() error: %v", err)
	}
	channel, _, err := apiClient.GetChannelByName(context.Background(), "town-square", server.TeamID, "")
	if err != nil {
		t.Fatalf("getting town-square: %v", err)
	}
	return apiClient, channel.Id
}

func createIntegrationPost(t *testing.T, apiClient *model.Client4, channelId, rootId, message string) *model.Post {
	t.Helper()
	post, _, err := apiClient.CreatePost(context.Background(), &model.Post{ChannelId: channelId, RootId: rootId, Message: message})
	if err != nil {
		t.Fatalf("creating post %q: %v", message, err)
	}
	return post
}

// sortedPostIdsCreatedAfter returns the IDs of the posts written after
// cursorMillis, sorted, which is what a fetch from that cursor has to find.
func sortedPostIdsCreatedAfter(posts []*model.Post, cursorMillis int64) []string {
	postIds := []string{}
	for _, post := range posts {
		if post.CreateAt > cursorMillis {
			postIds = append(postIds, post.Id)
		}
	}
	sort.Strings(postIds)
	return postIds
}

func TestIntegrationPostWaitThread(t *testing.T) {
	skipIntegration(t)
	suffix := model.NewId()
	result, output, err := runCommandJSON("post", "create", "town-square", "Wait root "+suffix)
	if err != nil {
		t.Fatalf("post create failed: %v\n%s", err, output)
	}
	rootId := result.(map[string]interface{})["id"].(string)

	_, err = runCommand("post", "wait", "--thread", rootId, "--timeout", "2s", "--interval", "1s")
	if err == nil || !strings.Contains(err.Error(), "no matching post") {
		t.Fatalf("expected a timeout before any reply, got: %v", err)
	}
	if exitCode := ExitCode(err); exitCode != ExitCodeTimeout {
		t.Errorf("exit code after a timeout = %d, want %d", exitCode, ExitCodeTimeout)
	}

	if output, err := runCommand("post", "reply", rootId, "registry is back "+suffix); err != nil {
		t.Fatalf("post reply failed: %v\n%s", err, output)
	}

	// The reply was written before this wait started, so only --after finds it.
	output, err = runCommand("post", "wait", "--thread", rootId, "--after", rootId, "--match", "back", "--timeout", "5s", "--interval", "1s")
	if err != nil {
		t.Fatalf("post wait --after failed: %v\n%s", err, output)
	}
	if !strings.Contains(output, "registry is back "+suffix) || strings.Contains(output, "Wait root") {
		t.Errorf("expected only the reply in post wait output, got: %s", output)
	}

	// Without --after or --since, a post that is already there does not count.
	_, err = runCommand("post", "wait", "--thread", rootId, "--timeout", "2s", "--interval", "1s")
	if ExitCode(err) != ExitCodeTimeout {
		t.Errorf("expected a timeout when the only reply predates the wait, got: %v", err)
	}
}

func TestIntegrationPostWaitChannelJSON(t *testing.T) {
	skipIntegration(t)
	suffix := model.NewId()
	result, output, err := runCommandJSON("post", "create", "town-square", "Wait anchor "+suffix)
	if err != nil {
		t.Fatalf("post create failed: %v\n%s", err, output)
	}
	anchorId := result.(map[string]interface{})["id"].(string)
	result, output, err = runCommandJSON("post", "create", "town-square", "Wait channel "+suffix)
	if err != nil {
		t.Fatalf("post create failed: %v\n%s", err, output)
	}
	wantedId := result.(map[string]interface{})["id"].(string)

	result, output, err = runCommandJSON("post", "wait", "town-square", "--after", anchorId, "--user", "@admin", "--timeout", "5s", "--interval", "1s")
	if err != nil {
		t.Fatalf("post wait --json failed: %v\n%s", err, output)
	}
	posts, _ := result.(map[string]interface{})["posts"].([]interface{})
	if len(posts) != 1 {
		t.Fatalf("expected exactly the post written after the anchor, got: %s", output)
	}
	if gotId := posts[0].(map[string]interface{})["id"]; gotId != wantedId {
		t.Errorf("post wait returned post %v, want %s", gotId, wantedId)
	}
}

func TestPostWaitRejectsSinceWithAfter(t *testing.T) {
	_, err := runCommand("post", "wait", "town-square", "--since", "1m", "--after", "postid")
	if err == nil || !strings.Contains(err.Error(), "since") || !strings.Contains(err.Error(), "after") {
		t.Errorf("expected --since and --after to be refused together, got: %v", err)
	}
}

func TestIntegrationPostWaitSourcePagesAThread(t *testing.T) {
	skipIntegration(t)
	apiClient, channelId := newIntegrationPostWaitClient(t)
	ctx := context.Background()
	suffix := model.NewId()
	root := createIntegrationPost(t, apiClient, channelId, "", "Paged thread root "+suffix)

	source := &postWaitSource{apiClient: apiClient, rootId: root.Id, pageSize: 2}
	newestCreateAt, err := source.newestCreateAt(ctx)
	if err != nil || newestCreateAt != root.CreateAt {
		t.Fatalf("newestCreateAt() of a thread with no replies = %d, %v, want the root's %d", newestCreateAt, err, root.CreateAt)
	}

	var replies []*model.Post
	for index := 0; index < 5; index++ {
		replies = append(replies, createIntegrationPost(t, apiClient, channelId, root.Id, "Paged thread reply "+suffix))
	}
	newestCreateAt, err = source.newestCreateAt(ctx)
	if err != nil || newestCreateAt != replies[4].CreateAt {
		t.Errorf("newestCreateAt() = %d, %v, want the last reply's %d", newestCreateAt, err, replies[4].CreateAt)
	}

	// Two posts to a page, so that five replies take three requests. With one
	// post to a page, the first page from the start holds only the root.
	for _, pageSize := range []int{1, 2} {
		source.pageSize = pageSize
		for _, cursorMillis := range []int64{0, root.CreateAt, replies[1].CreateAt, replies[4].CreateAt} {
			posts, _, err := source.fetchCreatedAfter(ctx, cursorMillis)
			if err != nil {
				t.Fatalf("page size %d: fetchCreatedAfter(%d) error: %v", pageSize, cursorMillis, err)
			}
			got := sortedPostIdsCreatedAfter(posts, cursorMillis)
			want := sortedPostIdsCreatedAfter(replies, cursorMillis)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("page size %d: fetchCreatedAfter(%d) = %v, want %v", pageSize, cursorMillis, got, want)
			}
			if len(posts) != len(want) {
				t.Errorf("page size %d: fetchCreatedAfter(%d) returned %d posts, want %d and nothing else", pageSize, cursorMillis, len(posts), len(want))
			}
		}
	}
}

func TestIntegrationPostWaitSourcePagesAChannel(t *testing.T) {
	skipIntegration(t)
	apiClient, channelId := newIntegrationPostWaitClient(t)
	ctx := context.Background()
	suffix := model.NewId()
	anchor := createIntegrationPost(t, apiClient, channelId, "", "Paged channel anchor "+suffix)

	var written []*model.Post
	for index := 0; index < 5; index++ {
		rootId := ""
		if index == 2 {
			rootId = anchor.Id // a reply counts as a post in the channel
		}
		written = append(written, createIntegrationPost(t, apiClient, channelId, rootId, "Paged channel post "+suffix))
	}
	want := sortedPostIdsCreatedAfter(written, anchor.CreateAt)

	// Two posts to a page makes the since response too long to trust, so the
	// channel is paged. The usual page size takes the since response as it is.
	for _, pageSize := range []int{2, postWaitPageSize} {
		source := &postWaitSource{apiClient: apiClient, channelId: channelId, pageSize: pageSize}
		posts, _, err := source.fetchCreatedAfter(ctx, anchor.CreateAt)
		if err != nil {
			t.Fatalf("page size %d: fetchCreatedAfter() error: %v", pageSize, err)
		}
		if got := sortedPostIdsCreatedAfter(posts, anchor.CreateAt); !reflect.DeepEqual(got, want) {
			t.Errorf("page size %d: fetchCreatedAfter() = %v, want %v", pageSize, got, want)
		}

		newestCreateAt, err := source.newestCreateAt(ctx)
		if err != nil || newestCreateAt != written[4].CreateAt {
			t.Errorf("page size %d: newestCreateAt() = %d, %v, want the last post's %d", pageSize, newestCreateAt, err, written[4].CreateAt)
		}
	}
}

func TestIntegrationPostWaitFindsAPostWrittenWhileWaiting(t *testing.T) {
	skipIntegration(t)
	apiClient, channelId := newIntegrationPostWaitClient(t)
	ctx := context.Background()
	suffix := model.NewId()
	root := createIntegrationPost(t, apiClient, channelId, "", "Waited thread root "+suffix)
	createIntegrationPost(t, apiClient, channelId, root.Id, "Waited thread earlier reply "+suffix)

	source := &postWaitSource{apiClient: apiClient, rootId: root.Id, pageSize: postWaitPageSize}
	cutoffMillis, err := source.newestCreateAt(ctx)
	if err != nil {
		t.Fatalf("newestCreateAt() error: %v", err)
	}

	type writtenReply struct {
		post *model.Post
		err  error
	}
	written := make(chan writtenReply, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		post, _, err := apiClient.CreatePost(ctx, &model.Post{ChannelId: channelId, RootId: root.Id, Message: "Waited thread late reply " + suffix})
		written <- writtenReply{post: post, err: err}
	}()

	selectedPosts, err := waitForPosts(ctx, source.fetchCreatedAfter,
		postWaitFilter{sinceMillis: cutoffMillis, rootId: root.Id}, time.Now().Add(20*time.Second), 100*time.Millisecond)
	reply := <-written
	if reply.err != nil {
		t.Fatalf("creating the late reply: %v", reply.err)
	}
	if err != nil {
		t.Fatalf("waitForPosts() error: %v", err)
	}
	if got := selectedPostIds(selectedPosts); !reflect.DeepEqual(got, []string{reply.post.Id}) {
		t.Errorf("waitForPosts() = %v, want only the late reply %s", got, reply.post.Id)
	}
}

func TestIntegrationPostWaitStopsWhenTheThreadIsDeleted(t *testing.T) {
	skipIntegration(t)
	apiClient, channelId := newIntegrationPostWaitClient(t)
	ctx := context.Background()
	root := createIntegrationPost(t, apiClient, channelId, "", "Deleted thread root "+model.NewId())
	source := &postWaitSource{apiClient: apiClient, rootId: root.Id, pageSize: postWaitPageSize}
	if _, err := apiClient.DeletePost(ctx, root.Id); err != nil {
		t.Fatalf("deleting the root: %v", err)
	}

	// No deadline: a wait that retried the refusal would never return.
	finished := make(chan error, 1)
	go func() {
		_, err := waitForPosts(ctx, source.fetchCreatedAfter, postWaitFilter{rootId: root.Id}, time.Time{}, 100*time.Millisecond)
		finished <- err
	}()
	select {
	case err := <-finished:
		if err == nil || !strings.Contains(err.Error(), "polling for posts") {
			t.Errorf("expected the wait to end with the server's refusal, got: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the wait kept polling a thread that no longer exists")
	}
}
