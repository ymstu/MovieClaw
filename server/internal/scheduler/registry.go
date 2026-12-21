// Package scheduler implements scheduled_task definitions and the cron/interval
// runner with task_run history.
package scheduler

import (
	"context"
	"sort"
	"sync"
)

type TriggerType string

const (
	Interval TriggerType = "interval"
	Cron     TriggerType = "cron"
)

type TaskFunc func(ctx context.Context) error

type TaskDefinition struct {
	Key                    string
	Title                  string
	TitleKey               string
	Description            string
	DescriptionKey         string
	DefaultTriggerType     TriggerType
	DefaultIntervalSeconds int
	DefaultCron            string
	DefaultEnabled         bool
	Handler                TaskFunc
}

var (
	registryMu sync.RWMutex
	registry   = map[string]TaskDefinition{}
)

func Register(def TaskDefinition) {
	if def.DefaultTriggerType == "" {
		def.DefaultTriggerType = Interval
	}
	registryMu.Lock()
	registry[def.Key] = def
	registryMu.Unlock()
}

func Get(key string) (TaskDefinition, bool) {
	registryMu.RLock()
	def, ok := registry[key]
	registryMu.RUnlock()
	return def, ok
}

func Iter() []TaskDefinition {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]TaskDefinition, 0, len(registry))
	for _, def := range registry {
		out = append(out, def)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
