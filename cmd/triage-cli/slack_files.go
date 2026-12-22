package main

import (
	"flag"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/valentin-yeo/triage/internal/slack"
)

func cmdSlackFile(args []string) {
	fs := flag.NewFlagSet("slack file", flag.ExitOnError)
	path := fs.String("o", "", "download destination (default: file name in current directory)")
	project := fs.String("project", "", "select workspace from project channels")
	team := fs.String("team", "", "Slack workspace team id")
	var c common
	c.attach(fs)
	flags, rest := splitFlagsPositional(args, valueFlags)
	_ = fs.Parse(flags)
	if len(rest) != 1 {
		fatal("slack file: need <file-id|permalink> [-o path] [--project P | --team ID]")
	}
	client := c.loadClient()
	var mapping *slack.Mapping
	if *project != "" {
		mapping = c.loadMapping()
	}
	teamID, fileID, err := slackFileWorkspace(client, mapping, rest[0], *project, *team)
	if err != nil {
		fatal("slack file: %v", err)
	}
	file, err := client.FileInfo(teamID, fileID)
	if err != nil {
		fatal("slack file: %v", err)
	}
	if err := client.DownloadFile(teamID, file, *path); err != nil {
		fatal("slack file: %v", err)
	}
	if c.jsonOut {
		emitJSON(file)
		return
	}
	fmt.Printf("downloaded: %s\n", firstNonEmpty(*path, filepath.Base(file.Name)))
}

func slackFileWorkspace(client *slack.Client, mapping *slack.Mapping, target, project, team string) (string, string, error) {
	fileID := target
	if strings.Contains(target, "://") {
		linkTeam, id, err := client.ParseFilePermalink(target)
		if err != nil {
			return "", "", err
		}
		if team != "" && team != linkTeam {
			return "", "", fmt.Errorf("--team does not match file permalink workspace")
		}
		team, fileID = linkTeam, id
	}
	if project != "" {
		p, ok := mapping.Project(project)
		if !ok || len(p.Slack) == 0 {
			return "", "", fmt.Errorf("project has no configured Slack channels")
		}
		if team == "" {
			team = p.Slack[0].Team
			for _, ref := range p.Slack {
				if ref.Team != team {
					return "", "", fmt.Errorf("project spans multiple workspaces; specify --team ID")
				}
			}
		} else {
			found := false
			for _, ref := range p.Slack {
				found = found || ref.Team == team
			}
			if !found {
				return "", "", fmt.Errorf("workspace is not mapped to project")
			}
		}
	}
	if team == "" {
		return "", "", fmt.Errorf("bare file id requires --project P or --team ID")
	}
	if _, ok := client.Config().Workspaces[team]; !ok {
		return "", "", fmt.Errorf("unknown workspace")
	}
	return team, fileID, nil
}

func slackFileLines(files []slack.File) string {
	var lines strings.Builder
	for _, file := range files {
		fmt.Fprintf(&lines, "  [file] %s", oneLine(firstNonEmpty(file.Name, file.Title, file.ID)))
		if file.Filetype != "" {
			fmt.Fprintf(&lines, " (%s)", oneLine(file.Filetype))
		}
		if link := firstNonEmpty(file.Permalink, file.URLPrivateDownload); link != "" {
			fmt.Fprintf(&lines, " %s", oneLine(link))
		}
		lines.WriteByte('\n')
	}
	return lines.String()
}
