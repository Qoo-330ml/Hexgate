package server

import (
	"testing"

	"github.com/robfig/cron/v3"
)

func TestListScheduledTasksSortsByNextRun(t *testing.T) {
	oldScheduler := cronScheduler
	oldMeta := cronSchedulerMeta
	defer func() {
		cronScheduler = oldScheduler
		cronSchedulerMeta = oldMeta
	}()

	cronScheduler = cron.New(cron.WithSeconds())
	resetScheduledTaskMeta()

	laterID, err := cronScheduler.AddFunc("@every 2h", func() {})
	if err != nil {
		t.Fatal(err)
	}
	rememberScheduledTask(laterID, "later")

	soonerID, err := cronScheduler.AddFunc("@every 1h", func() {})
	if err != nil {
		t.Fatal(err)
	}
	rememberScheduledTask(soonerID, "sooner")

	cronScheduler.Start()
	defer cronScheduler.Stop()

	tasks := listScheduledTasks()
	if len(tasks) != 2 {
		t.Fatalf("len(tasks) = %d, want 2", len(tasks))
	}
	if tasks[0].Name != "sooner" || tasks[1].Name != "later" {
		t.Fatalf("tasks = %#v, want sooner then later", tasks)
	}
}
