package commands

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/spf13/cobra"
)

func selectedPostIds(posts []*model.Post) []string {
	postIds := make([]string, 0, len(posts))
	for _, post := range posts {
		postIds = append(postIds, post.Id)
	}
	return postIds
}

func TestSelectNewPostsSkipsOldDeletedSystemAndRoot(t *testing.T) {
	posts := []*model.Post{
		{Id: "root", CreateAt: 2000},
		{Id: "before", RootId: "root", CreateAt: 1000},
		{Id: "atCutoff", RootId: "root", CreateAt: 1500},
		{Id: "deleted", RootId: "root", CreateAt: 1600, DeleteAt: 1700},
		{Id: "system", RootId: "root", CreateAt: 1650, Type: model.PostTypeAddToChannel},
		{Id: "later", RootId: "root", CreateAt: 1800},
		{Id: "first", RootId: "root", CreateAt: 1550},
		{Id: "otherThread", RootId: "elsewhere", CreateAt: 1900},
	}
	got := selectedPostIds(selectNewPosts(posts, postWaitFilter{sinceMillis: 1500, rootId: "root"}))
	want := []string{"first", "later"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("selectNewPosts() = %v, want %v", got, want)
	}
}

func TestSelectNewPostsChannelIncludesRootsAndReplies(t *testing.T) {
	posts := []*model.Post{
		{Id: "newRoot", CreateAt: 2000},
		{Id: "newReply", RootId: "oldRoot", CreateAt: 2100},
		{Id: "oldRoot", CreateAt: 500, UpdateAt: 2200},
		{Id: "joined", CreateAt: 2300, Type: model.PostTypeJoinChannel},
	}
	got := selectedPostIds(selectNewPosts(posts, postWaitFilter{sinceMillis: 1000}))
	want := []string{"newRoot", "newReply"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("selectNewPosts() = %v, want %v", got, want)
	}
}

func TestSelectNewPostsOrdersSameMillisecondById(t *testing.T) {
	posts := []*model.Post{
		{Id: "b", CreateAt: 2000},
		{Id: "c", CreateAt: 1900},
		{Id: "a", CreateAt: 2000},
	}
	got := selectedPostIds(selectNewPosts(posts, postWaitFilter{}))
	want := []string{"c", "a", "b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("selectNewPosts() = %v, want %v", got, want)
	}
}

func TestSelectNewPostsUserAndMessageFilters(t *testing.T) {
	posts := []*model.Post{
		{Id: "fromAlice", UserId: "alice", Message: "registry is back", CreateAt: 2000},
		{Id: "fromBob", UserId: "bob", Message: "registry is back", CreateAt: 2001},
		{Id: "aliceOther", UserId: "alice", Message: "still looking", CreateAt: 2002},
		{Id: "fromSelf", UserId: "me", Message: "registry is back?", CreateAt: 2003},
		{Id: "aliceInThread", UserId: "alice", RootId: "root", Message: "back in the thread", CreateAt: 2004},
	}
	tests := []struct {
		name   string
		filter postWaitFilter
		want   []string
	}{
		{"user", postWaitFilter{userId: "alice"}, []string{"fromAlice", "aliceOther", "aliceInThread"}},
		{"match", postWaitFilter{messagePattern: regexp.MustCompile(`(?i)\bback\b`)}, []string{"fromAlice", "fromBob", "fromSelf", "aliceInThread"}},
		{"excludeSelf", postWaitFilter{excludeUserId: "me"}, []string{"fromAlice", "fromBob", "aliceOther", "aliceInThread"}},
		{"combined", postWaitFilter{userId: "alice", messagePattern: regexp.MustCompile(`back`)}, []string{"fromAlice", "aliceInThread"}},
		{"threadAndUser", postWaitFilter{rootId: "root", userId: "alice"}, []string{"aliceInThread"}},
		{"threadAndOtherUser", postWaitFilter{rootId: "root", userId: "bob"}, []string{}},
	}
	for _, test := range tests {
		got := selectedPostIds(selectNewPosts(posts, test.filter))
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: selectNewPosts() = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestAdvancePostWaitCursor(t *testing.T) {
	overlapMillis := postWaitCursorOverlap.Milliseconds()
	tests := []struct {
		name         string
		cursorMillis int64
		posts        []*model.Post
		want         int64
	}{
		{"nothingRead", 5000, nil, 5000},
		{"newestWithinOverlap", 5000, []*model.Post{{CreateAt: 5000 + overlapMillis - 1}}, 5000},
		{"newestPastOverlap", 5000, []*model.Post{{CreateAt: 4000}, {CreateAt: 9000 + overlapMillis}}, 9000},
		{"neverMovesBack", 5000, []*model.Post{{CreateAt: 100}}, 5000},
	}
	for _, test := range tests {
		if got := advancePostWaitCursor(test.cursorMillis, test.posts); got != test.want {
			t.Errorf("%s: advancePostWaitCursor() = %d, want %d", test.name, got, test.want)
		}
	}
}

func TestPostWaitRequestTimeoutAt(t *testing.T) {
	now := time.Unix(1000, 0)
	tests := []struct {
		name     string
		deadline time.Time
		want     time.Duration
	}{
		{"noDeadline", time.Time{}, postWaitRequestTimeout},
		{"deadlineFarAway", now.Add(time.Hour), postWaitRequestTimeout},
		{"deadlineNear", now.Add(25 * time.Second), 25 * time.Second},
		{"deadlineVeryNear", now.Add(time.Second), postWaitMinimumRequestTimeout},
		{"deadlinePassed", now.Add(-time.Minute), postWaitMinimumRequestTimeout},
	}
	for _, test := range tests {
		if got := postWaitRequestTimeoutAt(test.deadline, now); got != test.want {
			t.Errorf("%s: postWaitRequestTimeoutAt() = %s, want %s", test.name, got, test.want)
		}
	}
}

func TestIsRequestRefused(t *testing.T) {
	tests := []struct {
		name     string
		response *model.Response
		want     bool
	}{
		{"noResponse", nil, false},
		{"badRequest", &model.Response{StatusCode: http.StatusBadRequest}, true},
		{"unauthorized", &model.Response{StatusCode: http.StatusUnauthorized}, true},
		{"forbidden", &model.Response{StatusCode: http.StatusForbidden}, true},
		{"notFound", &model.Response{StatusCode: http.StatusNotFound}, true},
		{"requestTimeout", &model.Response{StatusCode: http.StatusRequestTimeout}, false},
		{"tooManyRequests", &model.Response{StatusCode: http.StatusTooManyRequests}, false},
		{"internalServerError", &model.Response{StatusCode: http.StatusInternalServerError}, false},
		{"badGateway", &model.Response{StatusCode: http.StatusBadGateway}, false},
	}
	for _, test := range tests {
		if got := isRequestRefused(test.response); got != test.want {
			t.Errorf("%s: isRequestRefused() = %v, want %v", test.name, got, test.want)
		}
	}
}

// postWaitPoll is what one call to a scripted fetch function returns.
type postWaitPoll struct {
	posts    []*model.Post
	response *model.Response
	err      error
}

// newScriptedFetch returns a fetch function that answers its calls from polls,
// repeating the last one, and records the cursor of every call.
func newScriptedFetch(polls []postWaitPoll, cursors *[]int64) postWaitFetchFunc {
	return func(_ context.Context, cursorMillis int64) ([]*model.Post, *model.Response, error) {
		poll := polls[min(len(*cursors), len(polls)-1)]
		*cursors = append(*cursors, cursorMillis)
		return poll.posts, poll.response, poll.err
	}
}

func TestWaitForPostsAdvancesCursorUntilAMatch(t *testing.T) {
	overlapMillis := postWaitCursorOverlap.Milliseconds()
	var cursors []int64
	fetchCreatedAfter := newScriptedFetch([]postWaitPoll{
		{},
		{posts: []*model.Post{{Id: "fromBob", UserId: "bob", CreateAt: 500000}}},
		{posts: []*model.Post{{Id: "fromAlice", UserId: "alice", CreateAt: 600000}}},
	}, &cursors)

	selectedPosts, err := waitForPosts(context.Background(), fetchCreatedAfter,
		postWaitFilter{sinceMillis: 1000, userId: "alice"}, time.Time{}, time.Millisecond)
	if err != nil {
		t.Fatalf("waitForPosts() error = %v", err)
	}
	if got := selectedPostIds(selectedPosts); !reflect.DeepEqual(got, []string{"fromAlice"}) {
		t.Errorf("waitForPosts() = %v, want [fromAlice]", got)
	}
	// The poll that read nothing leaves the cursor at the cutoff, and the one
	// that read a post of somebody else moves it to just behind that post.
	wantCursors := []int64{1000, 1000, 500000 - overlapMillis}
	if !reflect.DeepEqual(cursors, wantCursors) {
		t.Errorf("cursors = %v, want %v", cursors, wantCursors)
	}
}

func TestWaitForPostsRetriesAFailedPoll(t *testing.T) {
	var cursors []int64
	fetchCreatedAfter := newScriptedFetch([]postWaitPoll{
		{err: errors.New("connection reset")},
		{response: &model.Response{StatusCode: http.StatusBadGateway}, err: errors.New("bad gateway")},
		{posts: []*model.Post{{Id: "reply", CreateAt: 2000}}},
	}, &cursors)

	selectedPosts, err := waitForPosts(context.Background(), fetchCreatedAfter,
		postWaitFilter{sinceMillis: 1000}, time.Time{}, time.Millisecond)
	if err != nil {
		t.Fatalf("waitForPosts() error = %v", err)
	}
	if got := selectedPostIds(selectedPosts); !reflect.DeepEqual(got, []string{"reply"}) {
		t.Errorf("waitForPosts() = %v, want [reply]", got)
	}
	if len(cursors) != 3 {
		t.Errorf("polled %d times, want 3", len(cursors))
	}
}

func TestWaitForPostsStopsWhenTheServerRefuses(t *testing.T) {
	refusal := errors.New("thread not found")
	var cursors []int64
	fetchCreatedAfter := newScriptedFetch([]postWaitPoll{
		{response: &model.Response{StatusCode: http.StatusNotFound}, err: refusal},
	}, &cursors)

	// No deadline: retrying this would never return.
	_, err := waitForPosts(context.Background(), fetchCreatedAfter, postWaitFilter{}, time.Time{}, time.Millisecond)
	if !errors.Is(err, refusal) {
		t.Fatalf("waitForPosts() error = %v, want it to wrap %v", err, refusal)
	}
	if len(cursors) != 1 {
		t.Errorf("polled %d times, want 1", len(cursors))
	}
}

func TestWaitForPostsTimesOutAfterALastPoll(t *testing.T) {
	var cursors []int64
	fetchCreatedAfter := newScriptedFetch([]postWaitPoll{{}}, &cursors)

	// The deadline has already passed, and the wait still polls once.
	_, err := waitForPosts(context.Background(), fetchCreatedAfter, postWaitFilter{},
		time.Now().Add(-time.Second), time.Hour)
	if !errors.Is(err, errPostWaitTimedOut) {
		t.Fatalf("waitForPosts() error = %v, want %v", err, errPostWaitTimedOut)
	}
	if len(cursors) != 1 {
		t.Errorf("polled %d times, want 1", len(cursors))
	}
}

func TestWaitForPostsTimesOutWhileEveryPollFails(t *testing.T) {
	var cursors []int64
	fetchCreatedAfter := newScriptedFetch([]postWaitPoll{{err: errors.New("connection refused")}}, &cursors)

	_, err := waitForPosts(context.Background(), fetchCreatedAfter, postWaitFilter{},
		time.Now().Add(300*time.Millisecond), 50*time.Millisecond)
	if !errors.Is(err, errPostWaitTimedOut) {
		t.Fatalf("waitForPosts() error = %v, want %v", err, errPostWaitTimedOut)
	}
	if len(cursors) < 2 {
		t.Errorf("polled %d times, want the failed poll retried", len(cursors))
	}
}

func TestWaitForPostsReturnsAPostFoundByTheLastPoll(t *testing.T) {
	var cursors []int64
	fetchCreatedAfter := newScriptedFetch([]postWaitPoll{
		{posts: []*model.Post{{Id: "reply", CreateAt: 2000}}},
	}, &cursors)

	selectedPosts, err := waitForPosts(context.Background(), fetchCreatedAfter,
		postWaitFilter{sinceMillis: 1000}, time.Now().Add(-time.Second), time.Hour)
	if err != nil {
		t.Fatalf("waitForPosts() error = %v", err)
	}
	if got := selectedPostIds(selectedPosts); !reflect.DeepEqual(got, []string{"reply"}) {
		t.Errorf("waitForPosts() = %v, want [reply]", got)
	}
}

func newPostWaitTestCommand() *cobra.Command {
	command := &cobra.Command{}
	command.Flags().String("thread", "", "")
	command.Flags().Duration("timeout", 0, "")
	command.Flags().Duration("interval", 30*time.Second, "")
	return command
}

func TestValidatePostWaitFlags(t *testing.T) {
	tests := []struct {
		name          string
		flags         map[string]string
		arguments     []string
		isErrorWanted bool
	}{
		{"channel", nil, []string{"town-square"}, false},
		{"thread", map[string]string{"thread": "abc"}, nil, false},
		{"neither", nil, nil, true},
		{"both", map[string]string{"thread": "abc"}, []string{"town-square"}, true},
		{"shortInterval", map[string]string{"interval": "100ms"}, []string{"town-square"}, true},
		{"negativeTimeout", map[string]string{"timeout": "-1s"}, []string{"town-square"}, true},
	}
	for _, test := range tests {
		command := newPostWaitTestCommand()
		for flagName, flagValue := range test.flags {
			if err := command.Flags().Set(flagName, flagValue); err != nil {
				t.Fatalf("%s: setting --%s: %v", test.name, flagName, err)
			}
		}
		err := validatePostWaitFlags(command, test.arguments)
		if (err != nil) != test.isErrorWanted {
			t.Errorf("%s: validatePostWaitFlags() error = %v, isErrorWanted %v", test.name, err, test.isErrorWanted)
		}
	}
}
