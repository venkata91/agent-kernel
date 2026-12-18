package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/venkata91/agent-kernel/internal/captain"
)

const todoUsage = `usage: ak todo COMMAND [flags] [args]

  add [-repo DIR|KEY] [-blocker LANE|PR_URL|TEXT] TEXT...
                            save open work without starting a lane
  ls [-repo DIR|KEY] [-all]   list open todos; -all includes done ones
  done ID                   mark a todo done, keeping its completion time

A todo is ready with no blocker, when its blocker lane is closed, or when
the stored forge read says its blocker PR URL merged. Other blockers wait.
`

func todoCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(strings.TrimSpace(todoUsage))
	}
	sub := args[0]
	if sub == "-h" || sub == "--help" || sub == "help" {
		fmt.Print(todoUsage)
		return nil
	}
	fs := flag.NewFlagSet("todo "+sub, flag.ContinueOnError)
	var repo, blocker string
	var all bool
	switch sub {
	case "add":
		fs.StringVar(&repo, "repo", "", "local checkout or known repo key")
		fs.StringVar(&blocker, "blocker", "", "lane id, PR URL or free text")
	case "ls":
		fs.StringVar(&repo, "repo", "", "only this repo's todos")
		fs.BoolVar(&all, "all", false, "include completed todos")
	case "done":
	default:
		return fmt.Errorf("unknown todo command %q\n\n%s", sub, todoUsage)
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if sub != "ls" && os.Getenv("AK_TOKEN") != "" {
		return errors.New("captain todos change at the user's word; a worker cannot change them (AK_TOKEN is set)")
	}
	rest := fs.Args()
	literal := len(args) > len(rest)+1 && args[len(args)-len(rest)-1] == "--"
	if sub == "add" && !literal {
		for _, a := range rest {
			if strings.HasPrefix(a, "-") {
				return fmt.Errorf("%s comes after the text; put flags first: ak todo add [flags] TEXT...", a)
			}
		}
	}
	var id int64
	switch sub {
	case "add":
		if len(rest) == 0 {
			return errors.New("usage: ak todo add [-repo DIR|KEY] [-blocker TEXT] TEXT...")
		}
	case "ls":
		if len(rest) != 0 {
			return errors.New("usage: ak todo ls [-repo DIR|KEY] [-all]")
		}
	case "done":
		if len(rest) != 1 {
			return errors.New("usage: ak todo done ID")
		}
		var err error
		id, err = strconv.ParseInt(rest[0], 10, 64)
		if err != nil || id <= 0 {
			return errors.New("todo id must be a positive integer")
		}
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	svc := &captain.Service{S: s, Home: home(), CLI: true}
	var out string
	switch sub {
	case "add":
		out, err = svc.AddTodo(repo, strings.Join(rest, " "), blocker)
	case "ls":
		out, err = svc.ListTodos(repo, all)
	case "done":
		out, err = svc.DoneTodo(id)
	}
	if err != nil {
		return err
	}
	fmt.Println(strings.TrimSuffix(out, "\n"))
	return nil
}
