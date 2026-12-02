package commands

import (
	"regexp"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/spf13/cobra"
)

func newWaitPostList(posts ...*model.Post) *model.PostList {
	postList := model.NewPostList()
	for _, post := range posts {
		postList.AddPost(post)
		postList.AddOrder(post.Id)
	}
	return postList
}

func selectedPostIds(posts []*model.Post) []string {
	postIds := make([]string, 0, len(posts))
	for _, post := range posts {
		postIds = append(postIds, post.Id)
	}
	return postIds
}

func TestSelectNewPostsSkipsOldDeletedAndRoot(t *testing.T) {
	postList := newWaitPostList(
		&model.Post{Id: "root", CreateAt: 2000},
		&model.Post{Id: "before", RootId: "root", CreateAt: 1000},
		&model.Post{Id: "atCutoff", RootId: "root", CreateAt: 1500},
		&model.Post{Id: "deleted", RootId: "root", CreateAt: 1600, DeleteAt: 1700},
		&model.Post{Id: "later", RootId: "root", CreateAt: 1800},
		&model.Post{Id: "first", RootId: "root", CreateAt: 1550},
		&model.Post{Id: "otherThread", RootId: "elsewhere", CreateAt: 1900},
	)
	selectedPosts := selectNewPosts(postList, postWaitFilter{sinceMillis: 1500, rootId: "root"})
	got := selectedPostIds(selectedPosts)
	want := []string{"first", "later"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("selectNewPosts() = %v, want %v", got, want)
	}
}

func TestSelectNewPostsChannelIncludesRootsAndReplies(t *testing.T) {
	postList := newWaitPostList(
		&model.Post{Id: "newRoot", CreateAt: 2000},
		&model.Post{Id: "newReply", RootId: "oldRoot", CreateAt: 2100},
		&model.Post{Id: "oldRoot", CreateAt: 500, UpdateAt: 2200},
	)
	got := selectedPostIds(selectNewPosts(postList, postWaitFilter{sinceMillis: 1000}))
	if len(got) != 2 || got[0] != "newRoot" || got[1] != "newReply" {
		t.Errorf("selectNewPosts() = %v, want [newRoot newReply]", got)
	}
}

func TestSelectNewPostsUserAndMessageFilters(t *testing.T) {
	postList := newWaitPostList(
		&model.Post{Id: "fromAlice", UserId: "alice", Message: "registry is back", CreateAt: 2000},
		&model.Post{Id: "fromBob", UserId: "bob", Message: "registry is back", CreateAt: 2001},
		&model.Post{Id: "aliceOther", UserId: "alice", Message: "still looking", CreateAt: 2002},
		&model.Post{Id: "fromSelf", UserId: "me", Message: "registry is back?", CreateAt: 2003},
	)
	tests := []struct {
		name   string
		filter postWaitFilter
		want   []string
	}{
		{"user", postWaitFilter{userId: "alice"}, []string{"fromAlice", "aliceOther"}},
		{"match", postWaitFilter{messagePattern: regexp.MustCompile(`(?i)\bback\b`)}, []string{"fromAlice", "fromBob", "fromSelf"}},
		{"excludeSelf", postWaitFilter{excludeUserId: "me"}, []string{"fromAlice", "fromBob", "aliceOther"}},
		{"combined", postWaitFilter{userId: "alice", messagePattern: regexp.MustCompile(`back`)}, []string{"fromAlice"}},
	}
	for _, test := range tests {
		got := selectedPostIds(selectNewPosts(postList, test.filter))
		if len(got) != len(test.want) {
			t.Errorf("%s: selectNewPosts() = %v, want %v", test.name, got, test.want)
			continue
		}
		for index := range got {
			if got[index] != test.want[index] {
				t.Errorf("%s: selectNewPosts() = %v, want %v", test.name, got, test.want)
				break
			}
		}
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
