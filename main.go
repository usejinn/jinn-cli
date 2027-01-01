// Command jinn is Jinn's CLI (go install usejinn.com/jinn@latest). It uses
// the same API as everything else, through the Go SDK (usejinn.com/go).
//
//	jinn login                                   sign this machine in (a person approves it in the console)
//	jinn functions                               list the account's functions
//	jinn function show|rm NAME|fnc_…             inspect or delete a function
//	jinn publish function.json                   make a function, or publish its next version
//	jinn run NAME|fnc_… [-p PROMPT] [--in DIR] [--out DIR] [--image IMG] [--env K=V]… [--secret K[=V]]… [--version N] [--webhook URL] [--ref REF] [--idempotency-key KEY] [--detach]
//	jinn exec TARGET [--workdir D] [--timeout T] -- COMMAND…
//	jinn commands TARGET [--since N]             list commands on a run or running machine
//	jinn command show|cancel TARGET cmd_…        inspect or cancel a command
//	jinn files [ls|cat|get|put] TARGET …         list, read, download, or upload files over E2E encrypted /pipe
//	jinn cp [--user USER] [--overwrite] LOCAL TARGET:PATH | TARGET:PATH LOCAL
//	jinn shell [--user USER] TARGET              a terminal in a run or machine (default user jinn)
//	jinn tunnel [--bind HOST] [--user USER] TARGET PORT [LOCAL:REMOTE…]  forward VM loopback ports locally
//	jinn finish run_… [--failed REASON]          end a run
//	jinn runs [--function NAME|fnc_…] [--state active|succeeded|failed] [--before CURSOR]
//	jinn show TARGET                             print a run (or a machine's active run) as JSON
//	jinn logs TARGET [--follow]                  print a run's log
//	jinn output run_… --out DIR                  download a run's output folder
//	jinn images                                  list the account's images and Jinn's bases
//	jinn image show|rm img_…|BASE                inspect or delete an image
//	jinn tools                                   list standard agent tools
//	jinn webhook-key                             print the account's webhook signing public key(s)
//	jinn providers                               list the account's providers
//	jinn models VENDOR                           list the models a vendor key can use (key on stdin)
//	jinn provider NAME|prv_… --vendor V --model M [--effort E] [--compact N] [--max-output N]
//	                                             make a provider, or publish its next version (key on stdin)
//	jinn provider rm NAME|prv_…                  delete a provider no function uses
//	jinn update                                  replace this binary with the latest signed release
//
// The key comes from JINN_KEY, else ~/.config/jinn/key (jinn login writes it).
// JINN_API changes the API's address.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	jinn "usejinn.com/go"
)

const usage = `jinn: run functions, manage machines, and act on runs.

  jinn login
  jinn machines                  jinn machine create [NAME] [--pool POOL] [--storage managed|zero-knowledge] [--size s|m|l|xl] [--image IMG] [--idle 10] [--timeout M] [--env K=V]… [--secret K[=V]]… [--setup CMD]… [--webhook URL] [--ref REF]
  jinn machine show|snapshot|rm NAME|SLUG|mch_…
  jinn machine start NAME|SLUG|mch_… [--env K=V]… [--secret K[=V]]… [--webhook URL] [--ref REF] [--wait]
  jinn machine stop NAME|SLUG|mch_… [--wait]
  jinn machine heartbeat NAME|SLUG|mch_… [--lease ID] [--ttl SECONDS] [--release]
  jinn machine update NAME|SLUG|mch_… [--pool POOL] [--size s|m|l|xl] [--idle N] [--name NAME] [--timeout M] [--webhook URL] [--ref REF] [--setup CMD]… [--env K=V]… [--secret K[=V]]… [--clear-setup] [--clear-env]
  jinn pools                     jinn pool create NAME [--fallback managed]
  jinn pool show|update|rm NAME …
  jinn hosts [--pool NAME]       jinn host create|join|drain|undrain|rm …
  jinn ssh TARGET [--user USER] [-- SSH_ARGS…]
  jinn ssh-keys                  jinn ssh-key init|add|rm …
  jinn functions                 jinn function show|rm NAME|fnc_…
  jinn publish function.json
  jinn run NAME|fnc_… [--pool POOL] [--storage managed|zero-knowledge] [--prompt PROMPT] [--in DIR] [--out DIR] [--image IMG] [--env K=V]… [--secret K[=V]]… [--version N] [--webhook URL] [--ref REF] [--idempotency-key KEY] [--detach]
  jinn exec TARGET [--workdir D] [--timeout T] -- COMMAND…
  jinn commands TARGET [--since N]   jinn command show|cancel TARGET cmd_…
  jinn files [ls] TARGET [PATH] [--user USER]
  jinn files cat|get|put TARGET …
  jinn cp [--user USER] [--overwrite] LOCAL TARGET:PATH | TARGET:PATH LOCAL
  jinn shell [--user USER] TARGET
  jinn tunnel [--bind HOST] [--user USER] TARGET PORT [LOCAL:REMOTE…]
  jinn finish run_… [--failed REASON]
  jinn runs [--function NAME|fnc_…] [--state active|succeeded|failed] [--before CURSOR]
  jinn show TARGET               jinn logs TARGET [--follow]
  jinn output run_… --out DIR
  jinn images                    jinn image show|rm img_…|BASE
  jinn tools                     jinn webhook-key
  jinn providers
  jinn models openai|anthropic|xai                 < vendor-key
  jinn provider NAME|prv_… --vendor V --model M [--effort E] [--compact N] [--max-output N]   < vendor-key
  jinn provider rm NAME|prv_…
  jinn version                   jinn update

TARGET is a run id (run_…) or a machine (NAME, SLUG or mch_…).
Vendor keys are read from stdin, never from a flag: echo "$OPENAI_API_KEY" | jinn models openai
--json (any command): print JSON, one document or one line per event.
Exit status: 0 done, 1 the run failed, 2 usage, 3 the API refused, 4 anything else.
jinn exec exits with the command's own status, and 125 when Jinn could not run it.
The key comes from JINN_KEY, else ~/.config/jinn/key. Docs: https://docs.usejinn.com/cli
`

// asJSON is --json: every command prints JSON on stdout (a document, or
// JSON lines for a stream) and errors as JSON on stderr.
var asJSON bool

// emit prints one JSON document as one line.
func emit(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

// The exit status says what kind of failure it was, so scripts and agents can
// branch on it without reading the message.
const (
	exitRunFailed = 1
	exitUsage     = 2
	exitRefused   = 3
	exitOther     = 4
)

// exitStatus is jinn exec's remote command's status: jinn exits with it.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("the command exited with %d", int(e)) }

// exitExecFailed is jinn exec's status when Jinn could not run the command,
// as docker exec's 125.
const exitExecFailed = 125

// usageError is a command used wrongly.
type usageError string

func (e usageError) Error() string { return string(e) }

// runFailed is a run that ended in failed.
type runFailed struct{ run jinn.Run }

func (e runFailed) Error() string {
	return fmt.Sprintf("%s failed: %s: %s", e.run.ID, e.run.Failure, e.run.Detail)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(exitUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var argv []string
	for _, a := range os.Args[1:] {
		if a == "--json" {
			asJSON = true
			continue
		}
		argv = append(argv, a)
	}
	if len(argv) == 0 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(exitUsage)
	}
	cmd, args := argv[0], argv[1:]
	var err error
	switch cmd {
	case "login":
		err = login(ctx)
	case "machines":
		err = machines(ctx)
	case "machine":
		err = machine(ctx, args)
	case "pools":
		err = poolsCmd(ctx)
	case "pool":
		err = poolCmd(ctx, args)
	case "hosts":
		err = hostsCmd(ctx, args)
	case "host":
		err = hostCmd(ctx, args)
	case "ssh":
		err = sshConnect(ctx, args)
	case "ssh-keys":
		err = sshKeys(ctx)
	case "ssh-key":
		err = sshKey(ctx, args)
	case "functions":
		err = functions(ctx)
	case "function":
		err = function(ctx, args)
	case "publish":
		err = publish(ctx, args)
	case "run":
		err = run(ctx, args)
	case "runs":
		err = runs(ctx, args)
	case "show":
		err = show(ctx, args)
	case "logs":
		err = logs(ctx, args)
	case "output":
		err = output(ctx, args)
	case "exec":
		err = execCommand(ctx, args)
	case "commands":
		err = commandsCmd(ctx, args)
	case "command":
		err = commandCmd(ctx, args)
	case "files":
		err = filesCmd(ctx, args)
	case "cp":
		err = cp(ctx, args)
	case "finish":
		err = finish(ctx, args)
	case "shell":
		err = shell(ctx, args)
	case "tunnel":
		err = tunnelCmd(ctx, args)
	case "images":
		err = images(ctx)
	case "image":
		err = image(ctx, args)
	case "tools":
		err = toolsCmd(ctx)
	case "webhook-key":
		err = webhookKeyCmd(ctx)
	case "providers":
		err = providers(ctx)
	case "models":
		err = models(ctx, args)
	case "provider":
		if len(args) > 0 && args[0] == "rm" {
			err = providerRm(ctx, args)
		} else {
			err = provider(ctx, args)
		}
	case "update":
		err = update(ctx, args)
	case "version", "--version":
		v := buildVersion()
		if asJSON {
			emit(map[string]string{"version": v})
		} else {
			fmt.Println("jinn", v)
		}
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		err = usageError(fmt.Sprintf("no command %q; run jinn help", cmd))
	}
	var status exitStatus
	if errors.As(err, &status) {
		os.Exit(int(status))
	}
	if err != nil {
		code, status, apiCode := exitOther, 0, ""
		var ue usageError
		var rf runFailed
		var ae *jinn.Error
		switch {
		case errors.As(err, &ue):
			code = exitUsage
		case cmd == "exec":
			code = exitExecFailed
		case errors.As(err, &rf):
			code = exitRunFailed
		case errors.As(err, &ae):
			code, status, apiCode = exitRefused, ae.Status, ae.Code
		}
		if errors.As(err, &ae) {
			status, apiCode = ae.Status, ae.Code
		}
		if asJSON {
			b, _ := json.Marshal(map[string]any{"error": err.Error(), "exit": code, "status": status, "code": apiCode})
			fmt.Fprintln(os.Stderr, string(b))
		} else {
			fmt.Fprintln(os.Stderr, "jinn:", strings.TrimPrefix(err.Error(), "jinn: "))
		}
		os.Exit(code)
	}
}

func apiURL() string {
	if u := os.Getenv("JINN_API"); u != "" {
		return u
	}
	return jinn.DefaultBaseURL
}

func keyFile() string {
	dir, _ := os.UserConfigDir()
	return filepath.Join(dir, "jinn", "key")
}

func client() (*jinn.Client, error) {
	key := os.Getenv("JINN_KEY")
	if key == "" {
		b, err := os.ReadFile(keyFile())
		if err != nil {
			return nil, errors.New("no key: run jinn login, or set JINN_KEY")
		}
		key = strings.TrimSpace(string(b))
	}
	c := jinn.New(key)
	c.BaseURL = apiURL()
	return c, nil
}

func login(ctx context.Context) error {
	host, _ := os.Hostname()
	name := "cli " + strings.Map(func(r rune) rune {
		if strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._@:/-", r) {
			return r
		}
		return '-'
	}, host)
	if len(name) > 64 {
		name = name[:64]
	}
	l, err := jinn.StartLogin(ctx, apiURL(), name)
	if err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"type": "login", "url": l.URL, "code": l.Code, "expires_at": l.ExpiresAt})
	} else {
		fmt.Printf("Open %s\nCheck that it shows %s, then approve.\n", l.URL, l.Code)
	}
	ctx, cancel := context.WithDeadline(ctx, time.Unix(l.ExpiresAt, 0))
	defer cancel()
	key, err := l.Wait(ctx, apiURL())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keyFile()), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(keyFile(), []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"type": "signed_in", "key_file": keyFile()})
	} else {
		fmt.Println("Signed in. The key is in", keyFile())
	}
	return nil
}

func functions(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Functions(ctx)
	if err == nil && asJSON {
		emit(list)
		return nil
	}
	for _, f := range list {
		last := "never run"
		if f.Last != nil {
			last = "last run " + f.Last.State + " " + f.Last.CreatedAt.Format(time.DateTime)
		}
		fmt.Printf("%-28s %-30s v%-4d %s\n", f.ID, f.Name, f.Latest, last)
	}
	return err
}

// functionID resolves a name to the account's one function of that name.
func functionID(ctx context.Context, c *jinn.Client, nameOrID string) (string, error) {
	if strings.HasPrefix(nameOrID, "fnc_") {
		return nameOrID, nil
	}
	list, err := c.Functions(ctx)
	if err != nil {
		return "", err
	}
	var ids []string
	for _, f := range list {
		if f.Name == nameOrID {
			ids = append(ids, f.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no function is named %s", nameOrID)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("%d functions are named %s; use an id: %s", len(ids), nameOrID, strings.Join(ids, ", "))
}

// publish reads {"name": …, …definition} and publishes the next version of
// the account's function with that name, or makes it.
func publish(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("usage: jinn publish function.json")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	var in struct {
		Name string `json:"name"`
		jinn.Definition
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	c, err := client()
	if err != nil {
		return err
	}
	id, err := functionID(ctx, c, in.Name)
	var v jinn.Version
	switch {
	case err == nil:
		v, err = c.Publish(ctx, id, in.Definition)
	case strings.HasPrefix(err.Error(), "no function"):
		v, err = c.CreateFunction(ctx, in.Name, in.Definition)
	}
	if err != nil {
		return err
	}
	if asJSON {
		emit(v)
		return nil
	}
	fmt.Printf("%s %s %s v%d\n", paint(green, "→"), in.Name, paint(cyan, v.Function), v.Version)
	return nil
}

// envFlags collects --env NAME=value, in order.
type envFlags []jinn.EnvVar

func (e *envFlags) String() string { return "" }
func (e *envFlags) Set(v string) error {
	name, value, ok := strings.Cut(v, "=")
	if !ok || name == "" {
		return fmt.Errorf("--env takes NAME=value, not %q", v)
	}
	*e = append(*e, jinn.EnvVar{Name: name, Value: value})
	return nil
}

// secretFlags collects --secret NAME[=value] (reads $NAME when =value is omitted).
type secretFlags []jinn.EnvVar

func (s *secretFlags) String() string { return "" }
func (s *secretFlags) Set(v string) error {
	name, val, hasVal := strings.Cut(v, "=")
	if name == "" {
		return fmt.Errorf("--secret takes NAME or NAME=value, not %q", v)
	}
	if !hasVal {
		var ok bool
		val, ok = os.LookupEnv(name)
		if !ok || val == "" {
			return fmt.Errorf("--secret %s: environment variable %s is unset or empty", name, name)
		}
	}
	*s = append(*s, jinn.EnvVar{Name: name, Secret: val})
	return nil
}

// resolveRunID returns target as-is when it is a run_… id, or resolves a
// machine (NAME, SLUG or mch_…) to its active run id.
func resolveRunID(ctx context.Context, c *jinn.Client, target string) (string, error) {
	if jinnRun(target) {
		return target, nil
	}
	m, err := c.Machine(ctx, target)
	if err != nil {
		return "", err
	}
	if m.ActiveRun == "" {
		return "", fmt.Errorf("machine %s is %s (no active run)", m.Slug, m.State)
	}
	return m.ActiveRun, nil
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usageError("usage: jinn run NAME|fnc_… [--prompt PROMPT] [--in DIR] [--out DIR] [--image IMG] [--env K=V]…")
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	prompt := fs.String("prompt", "", "the agent's task (a function with an agent)")
	fs.StringVar(prompt, "p", "", "the agent's task (a function with an agent)")
	in := fs.String("in", "", "the input folder")
	out := fs.String("out", "", "where to put the output folder")
	img := fs.String("image", "", "the disk to boot instead of the function's: img_… or a base")
	pool := fs.String("pool", "", "BYO host pool name (overrides the function's pool)")
	storage := fs.String("storage", "", "output image storage mode: managed or zero-knowledge")
	var env envFlags
	var secrets secretFlags
	fs.Var(&env, "env", "a variable for the run's commands, NAME=value (repeat it)")
	fs.Var(&secrets, "secret", "a secret variable for the run's commands, NAME or NAME=value (reads $NAME if =value omitted; repeat it)")
	version := fs.Int("version", 0, "the version (default: the latest)")
	webhook := fs.String("webhook", "", "where to send the run's events")
	ref := fs.String("ref", "", "your id for this run")
	once := fs.String("idempotency-key", "", "a start of this function with this key in the last 24 hours returns that run instead of a new one")
	detach := fs.Bool("detach", false, "print the run's id and return")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	c, err := client()
	if err != nil {
		return err
	}
	fnc, err := functionID(ctx, c, args[0])
	if err != nil {
		return err
	}
	allEnv := append(append([]jinn.EnvVar(nil), env...), secrets...)
	st := strings.ReplaceAll(strings.TrimSpace(*storage), "-", "_")
	req := jinn.RunRequest{Prompt: *prompt, Version: *version, Image: *img, Pool: *pool, Storage: st, Environment: allEnv, Webhook: *webhook, ExternalReference: *ref, IdempotencyKey: *once}
	if *in != "" {
		if req.Input, err = c.UploadFolder(ctx, *in); err != nil {
			return err
		}
	}
	r, err := c.StartRun(ctx, fnc, req)
	if err != nil {
		return err
	}
	switch {
	case asJSON && *detach:
		emit(r)
		return nil
	case asJSON:
		emit(map[string]any{"type": "run", "run": r})
	default:
		// The run's own state: a start that repeats an Idempotency-Key
		// returns its first run, which may be running or ended.
		fmt.Printf("%s %s %s\n", paint(cyan, r.ID), r.State, paint(dim, fmt.Sprintf("· %s v%d", args[0], r.Version)))
	}
	if *detach {
		return nil
	}
	// A run without an agent is yours to drive: jinn run returns once its
	// setup has finished, and jinn exec, cp and finish act on it.
	if !r.Agent {
		if r, err = c.WaitReady(ctx, r.ID); err != nil {
			return err
		}
		if r.Done() {
			if asJSON {
				emit(map[string]any{"type": "run", "run": r})
			}
			if r.State != jinn.Succeeded {
				return runFailed{r}
			}
			// Only a repeated Idempotency-Key returns a run that already
			// succeeded: someone finished it.
			if !asJSON {
				fmt.Printf("%s succeeded\n", paint(green, r.ID))
			}
			if *out != "" && r.Output != nil && r.Output.URL != "" {
				return download(ctx, c, r, *out)
			}
			return nil
		}
		if asJSON {
			emit(map[string]any{"type": "run", "run": r})
		} else {
			fmt.Printf("%s ready %s\n", paint(green, r.ID), paint(dim, "· jinn finish "+r.ID+" ends it"))
		}
		return nil
	}
	r, err = follow(ctx, c, r)
	if err != nil {
		return err
	}
	if r.State != jinn.Succeeded {
		return runFailed{r}
	}
	if !asJSON {
		fmt.Printf("%s in %s\n", paint(green, "✓ succeeded"), took(r))
	}
	if *out != "" && r.Output != nil && r.Output.URL != "" {
		return download(ctx, c, r, *out)
	}
	return nil
}

// shellWords joins a command's words for bash, quoting what needs it.
func shellWords(words []string) string {
	if len(words) == 1 {
		return words[0] // one word: already a command line
	}
	out := make([]string, len(words))
	for i, w := range words {
		if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,@%+") == "" {
			out[i] = w
		} else {
			out[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

// execCommand runs a command in a run or running machine, prints its output as
// it comes, and exits with its status.
func execCommand(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usageError("usage: jinn exec TARGET [--workdir D] [--timeout T] -- COMMAND…")
	}
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	workdir := fs.String("workdir", "", "where it runs (default: /workspace)")
	timeout := fs.Duration("timeout", 0, "how long it may take (default: 5m; at most 24h)")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	words := fs.Args()
	if len(words) == 0 {
		return usageError("usage: jinn exec TARGET [--workdir D] [--timeout T] -- COMMAND…")
	}
	c, err := client()
	if err != nil {
		return err
	}
	runID, err := resolveRunID(ctx, c, args[0])
	if err != nil {
		return err
	}
	cmd, err := c.SendCommand(ctx, runID, jinn.KindBash, jinn.BashArgs{Command: shellWords(words), Workdir: *workdir, TimeoutMS: timeout.Milliseconds()})
	if err != nil {
		return err
	}
	var after int64
	for {
		page, err := c.CommandOutput(ctx, runID, cmd.ID, after, 25*time.Second)
		if err != nil {
			return err
		}
		if page.Output != "" {
			if asJSON {
				emit(map[string]any{"type": "output", "output": page.Output})
			} else {
				fmt.Print(page.Output)
			}
		}
		after = page.Next
		if page.Done {
			break
		}
	}
	if cmd, err = c.Command(ctx, runID, cmd.ID, 0); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"type": "command", "command": cmd})
	}
	if cmd.State != jinn.CommandSucceeded {
		return fmt.Errorf("the command %s: %s", cmd.State, cmd.Error)
	}
	var res jinn.BashResult
	if err := json.Unmarshal(cmd.Result, &res); err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	if res.OutputBytes > after && !asJSON {
		fmt.Fprintf(os.Stderr, "jinn: %s of output were not kept; the command's result holds its start and end\n", size(res.OutputBytes-after))
	}
	if res.TimedOut && !asJSON {
		fmt.Fprintln(os.Stderr, "jinn: the command did not finish before its timeout")
	}
	if res.ExitCode != 0 {
		return exitStatus(res.ExitCode)
	}
	return nil
}

func commandsCmd(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usageError("usage: jinn commands TARGET [--since N]")
	}
	fs := flag.NewFlagSet("commands", flag.ContinueOnError)
	since := fs.Int64("since", 0, "list commands changed after sequence N")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	if fs.NArg() > 0 {
		return usageError("usage: jinn commands TARGET [--since N]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	runID, err := resolveRunID(ctx, c, args[0])
	if err != nil {
		return err
	}
	page, err := c.Commands(ctx, runID, *since, 0)
	if err != nil {
		return err
	}
	if asJSON {
		emit(page)
		return nil
	}
	for _, cmd := range page.Commands {
		fmt.Printf("%-28s %-8s %-10s %-7s seq=%-4d %s\n", paint(cyan, cmd.ID), cmd.Kind, cmd.State, cmd.Source, cmd.Sequence, cmd.CreatedAt.Local().Format("2006-01-02 15:04:05"))
	}
	return nil
}

func commandCmd(ctx context.Context, args []string) error {
	if len(args) != 3 || (args[0] != "show" && args[0] != "cancel") {
		return usageError("usage: jinn command show|cancel TARGET cmd_…")
	}
	c, err := client()
	if err != nil {
		return err
	}
	runID, err := resolveRunID(ctx, c, args[1])
	if err != nil {
		return err
	}
	var cmd jinn.Command
	if args[0] == "show" {
		cmd, err = c.Command(ctx, runID, args[2], 0)
	} else {
		cmd, err = c.CancelCommand(ctx, runID, args[2])
	}
	if err != nil {
		return err
	}
	if asJSON {
		emit(cmd)
		return nil
	}
	if args[0] == "cancel" {
		fmt.Printf("%s %s\n", paint(cyan, cmd.ID), cmd.State)
		return nil
	}
	b, _ := json.MarshalIndent(cmd, "", "  ")
	fmt.Println(string(b))
	return nil
}

// finish ends a run: succeeded, or failed with a reason.
func finish(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usageError("usage: jinn finish run_… [--failed REASON]")
	}
	fs := flag.NewFlagSet("finish", flag.ContinueOnError)
	failed := fs.String("failed", "", "end the run as failed, with this reason")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	c, err := client()
	if err != nil {
		return err
	}
	a := jinn.FinishArgs{State: jinn.Succeeded}
	if *failed != "" {
		a = jinn.FinishArgs{State: jinn.Failed, Detail: *failed}
	}
	res, err := c.Finish(ctx, args[0], a)
	if err != nil {
		return err
	}
	if !res.Accepted {
		if asJSON {
			emit(res)
		}
		return fmt.Errorf("the run's output was not accepted; it goes on:\n  %s", strings.Join(res.Problems, "\n  "))
	}
	r, err := c.Wait(ctx, args[0])
	if err != nil {
		return err
	}
	if asJSON {
		emit(r)
	} else {
		fmt.Println(strings.TrimSpace(fmt.Sprintf("%s %s %s", paint(cyan, r.ID), r.State, r.Failure)))
		if r.Output != nil && r.Output.Image != "" {
			fmt.Printf("image %s\n", paint(cyan, r.Output.Image))
		}
	}
	if r.State != jinn.Succeeded && *failed == "" {
		return runFailed{r}
	}
	return nil
}

func images(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Images(ctx)
	if err == nil && asJSON {
		emit(list)
		return nil
	}
	for _, img := range list {
		from := img.Run
		if img.Base {
			from = "base"
		}
		fmt.Printf("%-32s %-28s %9s  disk %9s  %s\n", img.ID, from, size(img.Bytes), size(img.DiskBytes), img.CreatedAt.Local().Format("2006-01-02 15:04"))
	}
	return err
}

// function inspects or deletes a function, by name or id.
func function(ctx context.Context, args []string) error {
	if len(args) != 2 || (args[0] != "show" && args[0] != "rm") {
		return usageError("usage: jinn function show|rm NAME|fnc_…")
	}
	c, err := client()
	if err != nil {
		return err
	}
	id, err := functionID(ctx, c, args[1])
	if err != nil {
		return err
	}
	if args[0] == "show" {
		fn, versions, err := c.Function(ctx, id)
		if err != nil {
			return err
		}
		out := map[string]any{"function": fn, "versions": versions}
		if asJSON {
			emit(out)
			return nil
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	if err := c.DeleteFunction(ctx, id); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]string{"deleted": id})
	}
	return nil
}

// providerRm deletes a provider that no function uses, by name or id.
func providerRm(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return usageError("usage: jinn provider rm NAME|prv_…")
	}
	c, err := client()
	if err != nil {
		return err
	}
	id, err := providerID(ctx, c, args[1])
	if err != nil {
		return err
	}
	if err := c.DeleteProvider(ctx, id); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]string{"deleted": id})
	}
	return nil
}

func image(ctx context.Context, args []string) error {
	if len(args) != 2 || (args[0] != "show" && args[0] != "rm") {
		return usageError("usage: jinn image show|rm img_…|BASE")
	}
	c, err := client()
	if err != nil {
		return err
	}
	if args[0] == "show" {
		img, err := c.Image(ctx, args[1])
		if err != nil {
			return err
		}
		if asJSON {
			emit(img)
			return nil
		}
		b, _ := json.MarshalIndent(img, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	if err := c.DeleteImage(ctx, args[1]); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]string{"deleted": args[1]})
	}
	return nil
}

func toolsCmd(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Tools(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		emit(list)
		return nil
	}
	for _, t := range list {
		fmt.Printf("%-14s %s\n", paint(cyan, t.Name), t.Description)
	}
	return nil
}

func webhookKeyCmd(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	keys, err := c.WebhookPublicKeys(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"keys": keys})
		return nil
	}
	for _, k := range keys {
		fmt.Println(k)
	}
	return nil
}

// download unpacks a run's output into dir and lists its files.
func download(ctx context.Context, c *jinn.Client, r jinn.Run, dir string) error {
	if err := c.DownloadOutput(ctx, r, dir); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"type": "output", "dir": dir, "files": r.Output.Files, "file_count": r.Output.FileCount})
		return nil
	}
	for _, f := range r.Output.Files {
		if !f.Dir {
			fmt.Printf("%s %s\n", filepath.Join(dir, f.Path), size(f.Bytes))
		}
	}
	return nil
}

// follow prints a run's log as it grows and returns the run once it ends.
// With --json it prints JSON lines: {"type":"run","run":…} when the run
// starts and when it ends, and {"type":"log",…} for each log event. It reads
// each part of the log once (LogSince). The host and the agent write their
// own parts, each when it flushes, so a new part can hold events older than
// ones already printed: each event is printed when it arrives.
func follow(ctx context.Context, c *jinn.Client, r jinn.Run) (jinn.Run, error) {
	read, running := map[string]bool{}, false
	for {
		var err error
		if r, err = c.Run(ctx, r.ID); err != nil {
			return r, err
		}
		if r.State != jinn.Queued && !running {
			running = true
			if asJSON {
				emit(map[string]any{"type": "run", "run": r})
			} else {
				fmt.Printf("%s running\n", paint(cyan, r.ID))
			}
		}
		if running {
			events, err := c.LogSince(ctx, r.ID, read)
			if err != nil {
				return r, err
			}
			for _, e := range events {
				if asJSON {
					emit(logLine(e))
				} else {
					printEvent(e)
				}
			}
		}
		if r.Done() {
			if asJSON {
				emit(map[string]any{"type": "run", "run": r})
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// logLine is a log event as one JSON object: type log, at, kind and its fields.
func logLine(e jinn.LogEvent) map[string]any {
	line := map[string]any{"type": "log", "at": e.At, "kind": e.Kind}
	for k, v := range e.Fields {
		line[k] = v
	}
	return line
}

// printEvent prints what the run did, one line each.
func printEvent(e jinn.LogEvent) {
	s := func(k string) string { v, _ := e.Fields[k].(string); return v }
	line := func(v string) string {
		v = strings.Join(strings.Fields(v), " ")
		if len(v) > 160 {
			v = v[:157] + "…"
		}
		return v
	}
	switch e.Kind {
	case "setup":
		code, _ := e.Fields["exit_code"].(float64)
		fmt.Printf("%s  %s  %s\n", paint(dim, "setup"), paint(dim, line(s("command"))), paint(dim, fmt.Sprintf("→ %d", int(code))))
	case "text":
		fmt.Printf("%s  %s\n", paint(violet, "agent"), line(s("text")))
	case "tool_call":
		fmt.Printf("%s  %s %s\n", paint(violet, "agent"), s("name"), paint(dim, line(s("arguments"))))
	case "tool_output":
		if failed, _ := e.Fields["error"].(bool); failed {
			fmt.Printf("       %s → %s\n", s("name"), paint(red, line(s("output"))))
		}
	case "retry":
		fmt.Printf("%s  %s\n", paint(amber, "retry"), line(s("error")))
	case "step_retry":
		waited, _ := e.Fields["waited_seconds"].(float64)
		fmt.Printf("%s  %s\n", paint(amber, "retry"), fmt.Sprintf("Jinn took the step again after %s: its first attempt did not finish", time.Duration(waited)*time.Second))
	case "command":
		if s("source") == "caller" {
			args, _ := json.Marshal(e.Fields["arguments"])
			fmt.Printf("%s  %s %s\n", paint(cyan, "you  "), s("command"), paint(dim, line(string(args))))
		}
	case "image":
		if s("error") == "" {
			b, _ := e.Fields["bytes"].(float64)
			fmt.Printf("%s  %s\n", paint(dim, "image"), paint(dim, "saved, "+size(int64(b))))
		}
	}
}

func runs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("runs", flag.ContinueOnError)
	function := fs.String("function", "", "one function's runs")
	state := fs.String("state", "", "active, succeeded or failed")
	before := fs.String("before", "", "pagination cursor from previous page")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error())
	}
	c, err := client()
	if err != nil {
		return err
	}
	q := jinn.RunsQuery{State: *state, Before: *before}
	if *function != "" {
		if q.Function, err = functionID(ctx, c, *function); err != nil {
			return err
		}
	}
	list, next, err := c.Runs(ctx, q)
	if err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"runs": list, "next": next})
		return nil
	}
	fns, err := c.Functions(ctx)
	if err != nil {
		return err
	}
	names, width := map[string]string{}, 8
	for _, f := range fns {
		names[f.ID] = f.Name
	}
	labelOf := func(r jinn.Run) (string, string) {
		if r.Function != "" {
			name := names[r.Function]
			if name == "" {
				name = r.Function
			}
			return name, fmt.Sprintf("v%-3d", r.Version)
		}
		if r.Machine != "" {
			return r.Machine, "mch "
		}
		return "-", "    "
	}
	for _, r := range list {
		lbl, _ := labelOf(r)
		width = max(width, len(lbl))
	}
	stateColour := map[string]string{jinn.Succeeded: green, jinn.Failed: red, jinn.Running: cyan, jinn.Queued: dim}
	for _, r := range list {
		lbl, ver := labelOf(r)
		fmt.Printf("%s  %-*s %s %s %s  %-7s %s\n", paint(cyan, r.ID), width, lbl, ver,
			paint(stateColour[r.State], fmt.Sprintf("%-9s", r.State)), r.CreatedAt.Local().Format("2006-01-02 15:04"), took(r), r.Failure)
	}
	if next != "" {
		fmt.Fprintf(os.Stderr, "%s\n", paint(dim, "next page: jinn runs --before "+next))
	}
	return nil
}

func show(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("usage: jinn show TARGET")
	}
	c, err := client()
	if err != nil {
		return err
	}
	runID, err := resolveRunID(ctx, c, args[0])
	if err != nil {
		return err
	}
	r, err := c.Run(ctx, runID)
	if err != nil {
		return err
	}
	if asJSON {
		emit(r)
		return nil
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	fmt.Println(string(b))
	return nil
}

func logs(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError("usage: jinn logs TARGET [--follow]")
	}
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	followFlag := fs.Bool("follow", false, "keep printing until the run ends")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	c, err := client()
	if err != nil {
		return err
	}
	runID, err := resolveRunID(ctx, c, args[0])
	if err != nil {
		return err
	}
	r, err := c.Run(ctx, runID)
	if err != nil {
		return err
	}
	if *followFlag {
		r, err = follow(ctx, c, r)
		if err == nil && !asJSON {
			fmt.Printf("%s %s %s\n", r.ID, r.State, r.Failure)
		}
		return err
	}
	events, err := c.Log(ctx, r.ID)
	if asJSON {
		for _, e := range events {
			emit(logLine(e))
		}
		return err
	}
	for _, e := range events {
		b, _ := json.Marshal(e.Fields)
		fmt.Printf("%s %-11s %s\n", e.At.Format("15:04:05"), e.Kind, b)
	}
	return err
}

func output(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError("usage: jinn output run_… --out DIR")
	}
	fs := flag.NewFlagSet("output", flag.ContinueOnError)
	out := fs.String("out", ".", "where to put the output folder")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	c, err := client()
	if err != nil {
		return err
	}
	r, err := c.Run(ctx, args[0])
	if err != nil {
		return err
	}
	if r.Output == nil {
		return fmt.Errorf("%s has no output: it is %s", r.ID, r.State)
	}
	return download(ctx, c, r, *out)
}

func providers(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Providers(ctx)
	if err == nil && asJSON {
		emit(list)
		return nil
	}
	for _, p := range list {
		v := p.Versions[0]
		effort := v.Model.ReasoningEffort
		if effort == "" {
			effort = "-"
		}
		fmt.Printf("%-28s %-24s v%-3d %-9s %-28s %s\n", p.ID, p.Name, p.Latest, v.Model.Provider, v.Model.Model, effort)
	}
	return err
}

// vendorKey reads a vendor's API key from stdin, so it never sits in a
// flag, the shell's history or the process list.
func vendorKey() (string, error) {
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprint(os.Stderr, "Paste the vendor's API key, then press Enter: ")
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 8192))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
	if key == "" {
		return "", errors.New("no key on stdin: echo \"$KEY\" | jinn …")
	}
	return key, nil
}

func models(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("usage: jinn models openai|anthropic|xai < vendor-key")
	}
	key, err := vendorKey()
	if err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Catalog(ctx, args[0], key)
	if err == nil && asJSON {
		emit(list)
		return nil
	}
	for _, m := range list {
		efforts := strings.Join(m.Efforts, ",")
		if m.DefaultEffort != "" {
			efforts += " (default " + m.DefaultEffort + ")"
		}
		fmt.Printf("%-36s %s\n", m.ID, efforts)
	}
	return err
}

// providerID resolves a name to the account's one provider of that name.
func providerID(ctx context.Context, c *jinn.Client, nameOrID string) (string, error) {
	if strings.HasPrefix(nameOrID, "prv_") {
		return nameOrID, nil
	}
	list, err := c.Providers(ctx)
	if err != nil {
		return "", err
	}
	var ids []string
	for _, p := range list {
		if p.Name == nameOrID {
			ids = append(ids, p.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no provider is named %s", nameOrID)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("%d providers are named %s; use an id: %s", len(ids), nameOrID, strings.Join(ids, ", "))
}

// provider makes a provider, or publishes the next version of the one
// named: a new key, a new model or both. Jinn checks the key and the model
// against the vendor's catalog.
func provider(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usageError("usage: jinn provider NAME|prv_… --vendor V --model M [--effort E] [--compact N] [--max-output N] < vendor-key")
	}
	fs := flag.NewFlagSet("provider", flag.ContinueOnError)
	vendor := fs.String("vendor", "", "openai, anthropic or xai")
	model := fs.String("model", "", "the model's id (jinn models VENDOR lists them)")
	effort := fs.String("effort", "", "the reasoning effort, if the model takes one")
	compact := fs.Int("compact", 200000, "the history size, in tokens, at which a run compacts")
	maxOutput := fs.Int("max-output", 0, "the most tokens per reply (0: the model's maximum)")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	if *vendor == "" || *model == "" {
		return usageError("name the --vendor and the --model")
	}
	key, err := vendorKey()
	if err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	m := jinn.Model{Provider: *vendor, Model: *model, ReasoningEffort: *effort, CompactAtTokens: *compact, MaxOutputTokens: *maxOutput}
	id, err := providerID(ctx, c, args[0])
	var p jinn.ProviderVersion
	switch {
	case err == nil:
		p, err = c.PublishProvider(ctx, id, m, key)
	case strings.HasPrefix(err.Error(), "no provider"):
		p, err = c.CreateProvider(ctx, args[0], m, key)
	}
	if err != nil {
		return err
	}
	if asJSON {
		emit(p)
		return nil
	}
	fmt.Printf("%s %s %s v%d · use %s@latest in a function's provider\n", paint(green, "→"), p.Name, paint(cyan, p.ID), p.Version, p.ID)
	return nil
}

// Colours, only on a terminal and never with NO_COLOR set.
const (
	cyan   = "38;2;92;240;255"
	violet = "38;2;139;92;255"
	green  = "38;2;184;255;92"
	red    = "38;2;255;92;138"
	amber  = "38;2;255;181;71"
	dim    = "2"
)

var colour = func() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}()

func paint(code, s string) string {
	if !colour {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func took(r jinn.Run) string {
	if r.StartedAt == nil || r.EndedAt == nil {
		return ""
	}
	d := r.EndedAt.Sub(*r.StartedAt)
	if d >= time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(100 * time.Millisecond).String()
}

func size(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1f KB", float64(n)/1e3)
	}
	return fmt.Sprintf("%d B", n)
}
