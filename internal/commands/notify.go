package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/fatih/color"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/spf13/cobra"
	"github.com/ziyan/mm/internal/client"
	"github.com/ziyan/mm/internal/printer"
)

func init() {
	notifyCommand := &cobra.Command{
		Use:   "notify",
		Short: "Stream real-time notifications via WebSocket",
		Long: `Stream real-time notifications via WebSocket until interrupted.

With --mentions, only new posts that mention you are printed, as the server
decides it: by name or keyword, through @channel, @all, @here or a group, and
in direct messages. Posts written while the stream is not connected are not
shown.

The command fails when the connection is lost, so a script can start it again.`,
		RunE: notifyRun,
	}
	notifyCommand.Flags().StringArray("event", nil, "Filter to specific event types (e.g., posted, typing)")
	notifyCommand.Flags().String("channel", "", "Filter to a specific channel name")
	notifyCommand.Flags().Bool("mentions", false, "Only new posts that mention you, direct messages included")

	rootCommand.AddCommand(notifyCommand)
}

// isPostMentioningUser reports whether event is a new post that mentions the
// user. The server lists the mentioned users as a JSON array inside a string.
func isPostMentioningUser(event *model.WebSocketEvent, userId string) bool {
	if event.EventType() != model.WebsocketEventPosted {
		return false
	}
	mentionsJson, _ := event.GetData()["mentions"].(string)
	var mentionedUserIds []string
	if err := json.Unmarshal([]byte(mentionsJson), &mentionedUserIds); err != nil {
		return false
	}
	return slices.Contains(mentionedUserIds, userId)
}

// printEventJson prints event as JSON on one line. The fields of a WebSocketEvent are not
// exported, so encoding it directly gives an empty object.
func printEventJson(event *model.WebSocketEvent) error {
	eventJson, err := event.ToJSON()
	if err != nil {
		return fmt.Errorf("commands: encoding event: %w", err)
	}
	_, err = fmt.Fprintf(printer.Stdout, "%s\n", eventJson)
	return err
}

func notifyRun(command *cobra.Command, arguments []string) error {
	apiClient, server, err := client.New()
	if err != nil {
		return err
	}
	ctx := context.Background()

	var mentionedUserId string
	if isMentionsOnly, _ := command.Flags().GetBool("mentions"); isMentionsOnly {
		currentUser, _, err := apiClient.GetMe(ctx, "")
		if err != nil {
			return fmt.Errorf("commands: getting current user: %w", err)
		}
		mentionedUserId = currentUser.Id
	}

	websocketUrl := client.WebSocketURL(server.URL)

	websocketClient, err := model.NewWebSocketClient4(websocketUrl, server.Token)
	if err != nil {
		return fmt.Errorf("commands: connecting to websocket: %w", err)
	}
	defer websocketClient.Close()

	websocketClient.Listen()

	eventFilter, _ := command.Flags().GetStringArray("event")
	channelFilter, _ := command.Flags().GetString("channel")

	var channelFilterId string
	if channelFilter != "" {
		channelId, err := resolveChannelId(ctx, apiClient, server.TeamID, channelFilter)
		if err != nil {
			return fmt.Errorf("commands: resolving --channel filter: %w", err)
		}
		channelFilterId = channelId
	}

	eventFilterSet := make(map[string]bool)
	for _, eventType := range eventFilter {
		eventFilterSet[eventType] = true
	}

	userCache := make(map[string]string)
	resolveUsername := func(userId string) string {
		if username, ok := userCache[userId]; ok {
			return username
		}
		user, _, err := apiClient.GetUser(ctx, userId, "")
		if err == nil {
			userCache[userId] = user.Username
			return user.Username
		}
		return userId[:8]
	}

	channelCache := make(map[string]string)
	resolveChannelName := func(channelId string) string {
		if channelName, ok := channelCache[channelId]; ok {
			return channelName
		}
		channel, _, err := apiClient.GetChannel(ctx, channelId)
		if err == nil {
			channelCache[channelId] = channel.DisplayName
			return channel.DisplayName
		}
		return channelId[:8]
	}

	bold := color.New(color.Bold)
	dim := color.New(color.Faint)

	if !printer.JSONOutput {
		printer.PrintInfo("Listening for events... (Ctrl+C to stop)")
	}

	signalChannel := make(chan os.Signal, 1)
	signal.Notify(signalChannel, syscall.SIGINT, syscall.SIGTERM)

	for {
		select {
		case <-signalChannel:
			if !printer.JSONOutput {
				printer.PrintInfo("\nDisconnected.")
			}
			return nil

		case <-websocketClient.PingTimeoutChannel:
			return fmt.Errorf("commands: websocket connection timed out")

		case event, ok := <-websocketClient.EventChannel:
			if !ok {
				return fmt.Errorf("commands: websocket connection closed")
			}

			eventType := string(event.EventType())

			if len(eventFilterSet) > 0 && !eventFilterSet[eventType] {
				continue
			}
			if mentionedUserId != "" && !isPostMentioningUser(event, mentionedUserId) {
				continue
			}
			if channelFilterId != "" {
				broadcast := event.GetBroadcast()
				if broadcast != nil && broadcast.ChannelId != channelFilterId {
					continue
				}
			}

			if printer.JSONOutput {
				if err := printEventJson(event); err != nil {
					return err
				}
				continue
			}

			switch eventType {
			case "posted":
				data := event.GetData()
				postJson, _ := data["post"].(string)
				var post model.Post
				if err := json.Unmarshal([]byte(postJson), &post); err != nil {
					continue
				}
				channelName, _ := data["channel_display_name"].(string)
				if channelName == "" {
					channelName = resolveChannelName(post.ChannelId)
				}
				senderName, _ := data["sender_name"].(string)
				if senderName == "" {
					senderName = resolveUsername(post.UserId)
				}
				senderName = strings.TrimPrefix(senderName, "@")

				prefix := ""
				if post.RootId != "" {
					prefix = dim.Sprint("[reply] ")
				}

				_, _ = fmt.Fprintf(printer.Stdout, "%s %s%s %s: %s\n",
					dim.Sprint(printer.FormatTime(post.CreateAt)),
					prefix,
					bold.Sprintf("#%s", channelName),
					bold.Sprint(senderName),
					post.Message,
				)

			case "typing":
				data := event.GetData()
				userId, _ := data["user_id"].(string)
				broadcast := event.GetBroadcast()
				channelId := ""
				if broadcast != nil {
					channelId = broadcast.ChannelId
				}
				_, _ = fmt.Fprintf(printer.Stdout, "%s #%s %s is typing...\n",
					dim.Sprint(printer.FormatTime(0)),
					resolveChannelName(channelId),
					resolveUsername(userId),
				)

			case "status_change":
				data := event.GetData()
				userId, _ := data["user_id"].(string)
				status, _ := data["status"].(string)
				_, _ = fmt.Fprintf(printer.Stdout, "%s %s is now %s\n",
					dim.Sprint("status"),
					resolveUsername(userId),
					status,
				)

			case "reaction_added", "reaction_removed":
				data := event.GetData()
				reactionJson, _ := data["reaction"].(string)
				var reaction model.Reaction
				if err := json.Unmarshal([]byte(reactionJson), &reaction); err != nil {
					continue
				}
				action := "reacted"
				if eventType == "reaction_removed" {
					action = "unreacted"
				}
				_, _ = fmt.Fprintf(printer.Stdout, "%s %s %s :%s: on %s\n",
					dim.Sprint("reaction"),
					resolveUsername(reaction.UserId),
					action,
					reaction.EmojiName,
					reaction.PostId[:8],
				)

			case "channel_created", "channel_deleted", "channel_updated":
				broadcast := event.GetBroadcast()
				channelId := ""
				if broadcast != nil {
					channelId = broadcast.ChannelId
				}
				_, _ = fmt.Fprintf(printer.Stdout, "%s channel %s: %s\n",
					dim.Sprint("channel"),
					eventType,
					resolveChannelName(channelId),
				)

			case "user_added", "user_removed":
				data := event.GetData()
				userId, _ := data["user_id"].(string)
				broadcast := event.GetBroadcast()
				channelId := ""
				if broadcast != nil {
					channelId = broadcast.ChannelId
				}
				_, _ = fmt.Fprintf(printer.Stdout, "%s %s %s in %s\n",
					dim.Sprint("member"),
					resolveUsername(userId),
					strings.TrimPrefix(eventType, "user_"),
					resolveChannelName(channelId),
				)

			default:
				_, _ = fmt.Fprintf(printer.Stdout, "%s %s\n",
					dim.Sprint("event"),
					eventType,
				)
			}
		}
	}
}
