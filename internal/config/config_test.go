package config

import (
	"testing"
	"time"
)

func TestExampleConfigLoads(t *testing.T) {
	c, err := Load("../../polish.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !c.FirstRun.Enabled || c.FirstRun.MaxDuration.D() != 90*time.Second {
		t.Errorf("first_run = %+v", c.FirstRun)
	}
	if !c.FirstRunFor("com.opera.browser") || !c.FirstRunFor("unknown.pkg") {
		t.Error("first run should default to on")
	}
	off := false
	b := c.Browsers["com.opera.browser"]
	b.FirstRun = &off
	c.Browsers["com.opera.browser"] = b
	if c.FirstRunFor("com.opera.browser") {
		t.Error("per-browser first_run: false ignored")
	}
	c.FirstRun.Enabled = false
	if c.FirstRunFor("unknown.pkg") {
		t.Error("first_run.enabled: false ignored")
	}
}
