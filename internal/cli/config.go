package cli

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

const usageConfig = `tentmaker config list [--json]
tentmaker config get KEY [--json]
tentmaker config set KEY VALUE [--json]

Inspect or change device settings without editing config.toml by hand.
Changing a setting validates the config, writes it atomically and reloads
the running service. List values take a comma-separated list (or "" to clear).`

type configKeySpec struct {
	get            func(c *config.Config) string
	set            func(c *config.Config, v string) error
	needsSetupNote string
}

func sizeKey(ptr func(*config.Config) *config.Size) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return ptr(c).String() },
		set: func(c *config.Config, v string) error {
			s, err := config.ParseSize(v)
			if err == nil {
				*ptr(c) = s
			}
			return err
		},
	}
}

func durKey(ptr func(*config.Config) *config.Duration, allowZero bool) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return ptr(c).D().String() },
		set: func(c *config.Config, v string) error {
			d, err := time.ParseDuration(v)
			if err != nil || d < 0 || (!allowZero && d == 0) {
				return fmt.Errorf("use a duration like 10m or 3h")
			}
			*ptr(c) = config.Duration(d)
			return nil
		},
	}
}

func boolKey(ptr func(*config.Config) *bool, setupNote string) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return strconv.FormatBool(*ptr(c)) },
		set: func(c *config.Config, v string) error {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("use true or false")
			}
			*ptr(c) = b
			return nil
		},
		needsSetupNote: setupNote,
	}
}

func intKey(ptr func(*config.Config) *int, minVal int) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return strconv.Itoa(*ptr(c)) },
		set: func(c *config.Config, v string) error {
			n, err := strconv.Atoi(v)
			if err != nil || n < minVal {
				return fmt.Errorf("use an integer >= %d", minVal)
			}
			*ptr(c) = n
			return nil
		},
	}
}

func listKey(ptr func(*config.Config) *[]string) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return strings.Join(*ptr(c), ",") },
		set: func(c *config.Config, v string) error { *ptr(c) = splitList(v); return nil },
	}
}

func enumKey(ptr func(*config.Config) *string, a, b string) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return *ptr(c) },
		set: func(c *config.Config, v string) error {
			if v != a && v != b {
				return fmt.Errorf("use %s or %s", a, b)
			}
			*ptr(c) = v
			return nil
		},
	}
}

func floatKey(ptr func(*config.Config) *float64, format func(float64) string, minVal float64, hint string) configKeySpec {
	return configKeySpec{
		get: func(c *config.Config) string { return format(*ptr(c)) },
		set: func(c *config.Config, v string) error {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n < minVal {
				return fmt.Errorf("%s", hint)
			}
			*ptr(c) = n
			return nil
		},
	}
}

var configKeys = map[string]configKeySpec{
	"job.memory":                 sizeKey(func(c *config.Config) *config.Size { return &c.Job.Memory }),
	"job.max_slots":              intKey(func(c *config.Config) *int { return &c.Job.MaxSlots }, 0),
	"job.max_duration":           durKey(func(c *config.Config) *config.Duration { return &c.Job.MaxDuration }, false),
	"job.idle_ttl":               durKey(func(c *config.Config) *config.Duration { return &c.Job.IdleTTL }, false),
	"job.cpus":                   floatKey(func(c *config.Config) *float64 { return &c.Job.CPUs }, cpus, 0, "use a number of CPUs like 4"),
	"cache_max":                  sizeKey(func(c *config.Config) *config.Size { return &c.CacheMax }),
	"history_max":                intKey(func(c *config.Config) *int { return &c.HistoryMax }, 0),
	"labels":                     listKey(func(c *config.Config) *[]string { return &c.Labels }),
	"budget.boost_needs_idle":    boolKey(func(c *config.Config) *bool { return &c.Budget.BoostNeedsIdle }, ""),
	"budget.idle_after":          durKey(func(c *config.Config) *config.Duration { return &c.Budget.IdleAfter }, true),
	"budget.pause_below_percent": intKey(func(c *config.Config) *int { return &c.Budget.PauseBelow }, 0),
	"budget.stop_below_percent":  intKey(func(c *config.Config) *int { return &c.Budget.StopBelow }, 0),
	"budget.on_battery":          enumKey(func(c *config.Config) *string { return &c.Budget.OnBattery }, "everyday", "off"),
	"guards.min_free_disk":       sizeKey(func(c *config.Config) *config.Size { return &c.Guards.MinFreeDisk }),
	"guards.stop_below_disk":     sizeKey(func(c *config.Config) *config.Size { return &c.Guards.StopBelowDisk }),
	"guards.min_free_memory":     sizeKey(func(c *config.Config) *config.Size { return &c.Guards.MinFreeMemory }),
	"guards.allow_lan":           boolKey(func(c *config.Config) *bool { return &c.Guards.AllowLAN }, "run `sudo tentmaker setup --yes` to update firewall rules"),
	"guards.pause_when_running":  listKey(func(c *config.Config) *[]string { return &c.Guards.PauseWhenRunning }),
	"guards.max_load_per_cpu": floatKey(func(c *config.Config) *float64 { return &c.Guards.MaxLoadPerCPU },
		func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }, 0, "use a non-negative number (0 disables the guard)"),
	"sandbox.users":   listKey(func(c *config.Config) *[]string { return &c.Sandbox.Users }),
	"sandbox.max_ttl": durKey(func(c *config.Config) *config.Duration { return &c.Sandbox.MaxTTL }, false),
	"mesh.wake":       boolKey(func(c *config.Config) *bool { return &c.Mesh.Wake }, ""),
	"mesh.pool": {
		get: func(c *config.Config) string { return c.Mesh.Pool },
		set: func(c *config.Config, v string) error {
			if !poolRe.MatchString(v) {
				return fmt.Errorf("use letters, digits, dot, dash or underscore")
			}
			c.Mesh.Pool = v
			return nil
		},
	},
	"update.auto":    boolKey(func(c *config.Config) *bool { return &c.Update.Auto }, ""),
	"update.channel": enumKey(func(c *config.Config) *string { return &c.Update.Channel }, "stable", "dev"),
}

type configView struct {
	OK    bool              `json:"ok"`
	Key   string            `json:"key,omitempty"`
	Value string            `json:"value,omitempty"`
	Items map[string]string `json:"items,omitempty"`
	Note  string            `json:"note,omitempty"`
}

func (a *app) cmdConfig(args []string) (any, error) {
	if wantsHelp(args) || len(args) == 0 {
		fmt.Fprintln(a.env.Stdout, usageConfig)
		return nil, nil
	}
	sub := args[0]
	f := a.flags("config "+sub, usageConfig)
	pos, err := a.parse(f, args[1:])
	if err != nil {
		return nil, err
	}
	switch sub {
	case "list":
		if len(pos) != 0 {
			return nil, usage("usage: tentmaker config list [--json]", "unexpected argument %q", pos[0])
		}
		cfg, err := a.mustConfig()
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(configKeys))
		for k := range configKeys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		items := make(map[string]string, len(keys))
		tw := tabwriter.NewWriter(a.env.Stdout, 0, 0, 2, ' ', 0)
		for _, k := range keys {
			v := configKeys[k].get(&cfg)
			items[k] = v
			if !a.json {
				fmt.Fprintf(tw, "%s\t%s\n", k, v)
			}
		}
		if !a.json {
			tw.Flush()
		}
		return configView{OK: true, Items: items}, nil
	case "get":
		if len(pos) != 1 {
			return nil, usage("usage: tentmaker config get KEY [--json]", "config get needs one KEY")
		}
		spec, ok := configKeys[pos[0]]
		if !ok {
			return nil, usage("run `tentmaker config list` to see supported keys", "unknown config key %q", pos[0])
		}
		cfg, err := a.mustConfig()
		if err != nil {
			return nil, err
		}
		val := spec.get(&cfg)
		a.out("%s\n", val)
		return configView{OK: true, Key: pos[0], Value: val}, nil
	case "set":
		if len(pos) != 2 {
			return nil, usage("usage: sudo tentmaker config set KEY VALUE [--json]", "config set needs KEY and VALUE")
		}
		spec, ok := configKeys[pos[0]]
		if !ok {
			return nil, usage("run `tentmaker config list` to see supported keys", "unknown config key %q", pos[0])
		}
		if err := a.needRoot(); err != nil {
			return nil, err
		}
		cfg, err := a.mustConfig()
		if err != nil {
			return nil, err
		}
		if err := spec.set(&cfg, pos[1]); err != nil {
			return nil, usage("fix the value for "+pos[0], "%s: %v", pos[0], err)
		}
		if err := a.saveConfig(cfg); err != nil {
			return nil, err
		}
		note := a.reload()
		if spec.needsSetupNote != "" {
			if note != "" {
				note += "; " + spec.needsSetupNote
			} else {
				note = spec.needsSetupNote
			}
		}
		val := spec.get(&cfg)
		a.out("%s = %s\n", pos[0], val)
		if note != "" {
			a.out("note: %s\n", note)
		}
		return configView{OK: true, Key: pos[0], Value: val, Note: note}, nil
	default:
		return nil, usage("usage: "+firstLine(usageConfig), "config takes list, get or set, not %q", sub)
	}
}
