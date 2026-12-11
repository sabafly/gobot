package bet

import (
	"time"

	"github.com/disgoorg/disgo/discord"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

// Definition returns the static command specification without requiring runtime dependencies.
func Definition() components.CommandDefinition {
	return generic.DefinitionFromCommand(components.CommandCategoryEconomy, buildCommand)
}

func Command(c *components.Components) components.Command {
	return buildCommand().SetComponent(c)
}

func buildCommand() *generic.Command {
	return &generic.Command{
		Namespace: "bet",
		CommandCreate: []discord.ApplicationCommandCreate{
			discord.SlashCommandCreate{
				Name:                     "bet",
				Description:              "Manage currency betting sessions",
				DescriptionLocalizations: i18n.TranslateTextMap("command.bet.description"),
				IntegrationTypes: []discord.ApplicationIntegrationType{
					discord.ApplicationIntegrationTypeGuildInstall,
				},
				Contexts: []discord.InteractionContextType{
					discord.InteractionContextTypeGuild,
				},
				Options: []discord.ApplicationCommandOption{
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "create",
						Description:              "Create a new betting session",
						DescriptionLocalizations: i18n.TranslateTextMap("command.bet.sub.create.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionString{
								Name:                     "mode",
								Description:              "Bet mode",
								DescriptionLocalizations: i18n.TranslateTextMap("command.bet.option.mode.description"),
								Required:                 true,
								Choices: []discord.ApplicationCommandOptionChoiceString{
									{
										Name:              i18n.TranslateText(discord.LocaleJapanese, "command.bet.mode.poll"),
										NameLocalizations: i18n.TranslateTextMap("command.bet.mode.poll"),
										Value:             string(models.BetModePoll),
									},
									{
										Name:              i18n.TranslateText(discord.LocaleJapanese, "command.bet.mode.race"),
										NameLocalizations: i18n.TranslateTextMap("command.bet.mode.race"),
										Value:             string(models.BetModeRace),
									},
								},
							},
							discord.ApplicationCommandOptionString{
								Name:                     "title",
								Description:              "Bet title",
								DescriptionLocalizations: i18n.TranslateTextMap("command.bet.option.title.description"),
								Required:                 true,
								MinLength:                new(1),
								MaxLength:                new(models.MaxBetTitleLength),
							},
							discord.ApplicationCommandOptionBool{
								Name:                     "allow_vote_change",
								NameLocalizations:        i18n.TranslateCommandOptionMap("command.bet.option.allow_vote_change.name"),
								Description:              "Allow users to change their chosen option before closing (default: false)",
								DescriptionLocalizations: i18n.TranslateTextMap("command.bet.option.allow_vote_change.description"),
								Required:                 false,
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "list",
						Description:              "List active betting sessions in this server",
						DescriptionLocalizations: i18n.TranslateTextMap("command.bet.sub.list.description"),
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "info",
						Description:              "Show details of a betting session",
						DescriptionLocalizations: i18n.TranslateTextMap("command.bet.sub.info.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionString{
								Name:                     "session_id",
								Description:              "Target betting session",
								DescriptionLocalizations: i18n.TranslateTextMap("command.bet.option.session_id.description"),
								Required:                 true,
								Autocomplete:             true,
							},
						},
					},
					discord.ApplicationCommandOptionSubCommand{
						Name:                     "cancel",
						Description:              "Cancel an active betting session and refund all funds",
						DescriptionLocalizations: i18n.TranslateTextMap("command.bet.sub.cancel.description"),
						Options: []discord.ApplicationCommandOption{
							discord.ApplicationCommandOptionString{
								Name:                     "session_id",
								Description:              "Target betting session",
								DescriptionLocalizations: i18n.TranslateTextMap("command.bet.option.session_id.description"),
								Required:                 true,
								Autocomplete:             true,
							},
						},
					},
				},
			},
		},
		CommandHandlers: map[string]generic.PermissionCommandHandler{
			"/bet/create": generic.PCommandHandler{
				Permission:     []generic.Permission{generic.PermissionString("bet.use")},
				CommandHandler: handleCreateCommand,
			},
			"/bet/list": generic.PCommandHandler{
				Permission:     []generic.Permission{generic.PermissionString("bet.use")},
				CommandHandler: handleListCommand,
			},
			"/bet/info": generic.PCommandHandler{
				Permission:     []generic.Permission{generic.PermissionString("bet.use")},
				CommandHandler: handleInfoCommand,
			},
			"/bet/cancel": generic.PCommandHandler{
				Permission:     []generic.Permission{generic.PermissionString("bet.use")},
				CommandHandler: handleCancelCommand,
			},
		},
		AutocompleteHandlers: map[string]generic.PermissionAutocompleteHandler{
			"/bet/info:session_id": generic.PAutocompleteHandler{
				Permission:          []generic.Permission{generic.PermissionString("bet.use")},
				AutocompleteHandler: handleInfoAutocomplete,
			},
			"/bet/cancel:session_id": generic.PAutocompleteHandler{
				Permission:          []generic.Permission{generic.PermissionString("bet.use")},
				AutocompleteHandler: handleCancelAutocomplete,
			},
		},
		ModalHandlers: map[string]generic.PermissionModalHandler{
			"bet:create_poll": generic.PModalHandler{
				Permission:   []generic.Permission{generic.PermissionString("bet.use")},
				ModalHandler: handleCreatePollModal,
			},
			"bet:create_race": generic.PModalHandler{
				Permission:   []generic.Permission{generic.PermissionString("bet.use")},
				ModalHandler: handleCreateRaceModal,
			},
			"bet:wager":  generic.ModalHandler(handleWagerModal),
			"bet:decide": generic.ModalHandler(handleDecideModal),
		},
		ComponentHandlers: map[string]generic.PermissionComponentHandler{
			"bet:entry_btn": generic.PComponentHandler{
				ComponentHandler: handleEntryButton,
			},
			"bet:start_vote_btn": generic.PComponentHandler{
				ComponentHandler: handleStartVoteButton,
			},
			"bet:wager_btn": generic.PComponentHandler{
				ComponentHandler: handleWagerButton,
			},
			"bet:close_vote_btn": generic.PComponentHandler{
				ComponentHandler: handleCloseVoteButton,
			},
			"bet:decide_btn": generic.PComponentHandler{
				ComponentHandler: handleDecideButton,
			},
			"bet:cancel_btn": generic.PComponentHandler{
				ComponentHandler: handleCancelButton,
			},
			"bet:list_page": generic.PComponentHandler{
				ComponentHandler: handleListPageButton,
			},
		},
		Schedulers: []components.Scheduler{
			{
				Duration: time.Minute,
				Worker:   betSchedulerWorker,
			},
		},
	}
}
