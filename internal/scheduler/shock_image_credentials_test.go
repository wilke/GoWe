package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// imageTask is a task whose tool runs a container image stored as a Shock
// node on host (RuntimeHints.Image), with nothing else to stage.
func imageTask(exec model.ExecutorType, host string, service bool) *model.Task {
	t := &model.Task{ExecutorType: exec, RuntimeHints: &model.RuntimeHints{
		Image: &model.ImageSpec{Host: host, NodeID: storageTestNode, SHA256: strings.Repeat("a", 64)},
	}}
	if service {
		t.RuntimeHints.Service = &model.ServiceSpec{PortInput: "port"}
	}
	return t
}

// A Shock container image counts as a Shock location of the task wherever
// the scheduler decides whether a task touches Shock: the submitter's token
// is attached for the worker's fetch and its lifetime checked, a service
// identity's batch or service task gets the storage credential, and the
// image's host must be the storage host.
func TestShockImage_CountsAsShockLocation(t *testing.T) {
	t.Run("user token attached to a worker task with a Shock image", func(t *testing.T) {
		for _, exec := range []model.ExecutorType{model.ExecutorTypeWorker, model.ExecutorTypeLocal} {
			task := imageTask(exec, storageTestHost, false)
			sub := &model.Submission{SubmittedBy: "alice@bvbrc", UserToken: credTestToken}
			if got, want := taskNeedsStagingToken(task, sub), exec == model.ExecutorTypeWorker; got != want {
				t.Errorf("%s: taskNeedsStagingToken = %v, want %v", exec, got, want)
			}
			(&Loop{}).addUserToken(task, sub)
			got := task.RuntimeHints.StagerOverrides != nil && task.RuntimeHints.StagerOverrides.HTTPCredential != nil
			if want := exec == model.ExecutorTypeWorker; got != want {
				t.Errorf("%s: token attached = %v, want %v", exec, got, want)
			}
			if task.RuntimeHints.InjectBVBRCToken {
				t.Errorf("%s: injection set", exec)
			}
		}
		// A user's service task gets it too (fetched before the scrub).
		task := imageTask(model.ExecutorTypeWorker, storageTestHost, true)
		(&Loop{}).addUserToken(task, &model.Submission{SubmittedBy: "alice@bvbrc", UserToken: credTestToken})
		if task.RuntimeHints.StagerOverrides == nil || task.RuntimeHints.StagerOverrides.HTTPCredential == nil {
			t.Error("service task with a Shock image: no token")
		}
		// Without an image nothing to stage: no token.
		plain := &model.Task{ExecutorType: model.ExecutorTypeWorker, RuntimeHints: &model.RuntimeHints{}}
		(&Loop{}).addUserToken(plain, &model.Submission{SubmittedBy: "alice@bvbrc", UserToken: credTestToken})
		if plain.RuntimeHints.StagerOverrides != nil {
			t.Error("plain task got a token")
		}
	})

	t.Run("token lifetime: 1 h rule", func(t *testing.T) {
		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		task := imageTask(model.ExecutorTypeWorker, storageTestHost, false)
		task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: credTestToken}}
		if !taskUsesShock(task, &model.Submission{}) {
			t.Fatal("taskUsesShock = false")
		}
		err := checkTokenLifetime(task, &model.Submission{TokenExpiry: now.Add(30 * time.Minute)}, now)
		if err == nil || !strings.Contains(err.Error(), "less than 1 hour") {
			t.Errorf("30 min left: err = %v", err)
		}
		if err := checkTokenLifetime(task, &model.Submission{TokenExpiry: now.Add(2 * time.Hour)}, now); err != nil {
			t.Errorf("2 h left: %v", err)
		}
	})

	t.Run("storage credential", func(t *testing.T) {
		tests := []struct {
			name       string
			task       *model.Task
			storageTok string
			wantCred   bool
			wantErr    string
		}{
			{name: "batch task, image on the storage host", task: imageTask(model.ExecutorTypeWorker, storageTestHost, false), storageTok: storageTestToken, wantCred: true},
			{name: "batch task, image on the storage host with :443", task: imageTask(model.ExecutorTypeWorker, storageTestHost+":443", false), storageTok: storageTestToken, wantCred: true},
			{name: "batch task, image on another host", task: imageTask(model.ExecutorTypeWorker, "other.example.org", false), storageTok: storageTestToken, wantErr: "container image is on Shock host \"other.example.org\""},
			{name: "batch task, no storage token", task: imageTask(model.ExecutorTypeWorker, storageTestHost, false), wantErr: model.StorageCredentialMissing},
			{name: "service task, image on the storage host: the image credential", task: imageTask(model.ExecutorTypeWorker, storageTestHost, true), storageTok: storageTestToken, wantCred: true},
			{name: "service task, image on another host", task: imageTask(model.ExecutorTypeWorker, "other.example.org", true), storageTok: storageTestToken, wantErr: model.ServiceStorageCredentialRefused},
			{name: "service task, no storage token", task: imageTask(model.ExecutorTypeWorker, storageTestHost, true), wantErr: model.ServiceShockImageRefused},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				sub := &model.Submission{SubmittedBy: storageTestService, StorageToken: tc.storageTok}
				if tc.storageTok != "" {
					sub.StorageHost = storageTestHost
				}
				err := storageCredentialRefusal(tc.task, sub)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("err = %v, want %q", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				addStorageCredential(tc.task, sub)
				if got := storageCred(tc.task) == storageTestToken && storageCredHost(tc.task) == storageTestHost; got != tc.wantCred {
					t.Errorf("credential attached = %v, want %v", got, tc.wantCred)
				}
			})
		}
	})
}
