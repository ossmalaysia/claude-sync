package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/ossmalaysia/claude-sync/internal/claudeapi"
	"github.com/ossmalaysia/claude-sync/internal/store"
)

// pullSkills saves every personal skill (never Anthropic's built-in ones) as a
// .skill package holding all of its files. Skills whose updated_at is
// unchanged since the last pull are not downloaded again.
func pullSkills(ctx context.Context, api API, st *store.Store, org string, opts Options, report Reporter, res *PullResult) error {
	skills, _, err := withRetry(ctx, opts, func() ([]claudeapi.Skill, error) { return api.ListSkills(ctx, org) })
	if errors.Is(err, claudeapi.ErrNotFound) {
		return nil // the account has no skills feature
	}
	if err != nil {
		return err
	}
	for _, sk := range skills {
		if !sk.Personal() {
			continue
		}
		res.Skills++
		if saved, ok, err := st.LoadSkill(sk.ID); err != nil {
			return err
		} else if ok && saved.UpdatedAt == sk.UpdatedAt {
			continue
		}
		pkg, _, err := withRetry(ctx, opts, func() ([]byte, error) { return api.DownloadSkill(ctx, org, sk.ID) })
		if err != nil {
			if stopErr(err) != nil || errors.Is(err, claudeapi.ErrSessionGone) {
				return err
			}
			fail := Failure{Item: "skill " + sk.Name, Error: err.Error()}
			res.Failed = append(res.Failed, fail)
			report.emit(Event{Stage: "pull", Level: "warn", Message: fail.Item + ": " + fail.Error})
			continue
		}
		meta := store.SkillMeta{ID: sk.ID, Name: sk.Name, Description: sk.Description, Source: sk.Source, UpdatedAt: sk.UpdatedAt, SizeBytes: int64(len(pkg))}
		if err := st.SaveSkill(meta, pkg); err != nil {
			return err
		}
		res.SkillsRead++
		report.emit(Event{Stage: "pull", Level: "info", Message: "skill " + sk.Name})
	}
	return nil
}

// PushSkillsOnly bypasses project selection, including the optional destination
// for chats outside projects. It shares the normal skill checks and checkpoints.
func PushSkillsOnly(ctx context.Context, api API, st *store.Store, state *store.State, org string, opts Options, report Reporter) (PushResult, error) {
	var res PushResult
	if org == "" || (state.TargetOrg != "" && state.TargetOrg != org) {
		return res, ErrOrgMismatch
	}
	r := &pushRun{ctx: ctx, api: api, st: st, state: state, org: org, opts: opts, report: report, res: &res}
	err := r.pushSkills()
	return res, err
}

// pushSkills checks the target before uploading and never overwrites skills.
func (r *pushRun) pushSkills() error {
	settings, err := r.st.LoadSettings()
	if err != nil || settings.SkipSkills {
		return err
	}
	r.project, r.current = "Skills", ""
	r.state.TargetOrg = r.org
	r.report.emit(Event{Stage: "skills", Level: "info", Message: "Checking target skills…"})
	if err := r.reconcileSkills(); err != nil {
		return err
	}
	if err := r.save(); err != nil {
		return err
	}
	skills, err := r.st.ListSkills()
	if err != nil || len(skills) == 0 {
		return err
	}
	if r.state.Skills == nil {
		r.state.Skills = map[string]*store.ItemState{}
	}
	var pending []store.SkillMeta
	for _, sk := range skills {
		if it := r.state.Skills[sk.ID]; it != nil && it.Status == store.StatusConflict {
			r.res.Conflicts = append(r.res.Conflicts, "Skills: "+sk.Name+": "+it.Error)
			continue
		}
		if it := r.state.Skills[sk.ID]; it == nil || it.Status != store.StatusDone {
			pending = append(pending, sk)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	existing, _, err := withRetry(r.ctx, r.opts, func() ([]claudeapi.Skill, error) { return r.api.ListSkills(r.ctx, r.org) })
	if errors.Is(err, claudeapi.ErrNotFound) {
		existing, err = nil, nil // no listing: uploads report their own errors
	}
	if err != nil {
		if stop := stopErr(err); stop != nil {
			return stop
		}
		return fmt.Errorf("list target skills: %w", err)
	}
	have := map[string]bool{}
	for _, s := range existing {
		have[s.Name] = true
	}
	// Multiple source IDs can represent the same skill. Only reuse an upload
	// after its name and package contents both match.
	uploaded := make(map[string]string)
	for i, sk := range pending {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		r.report.emit(Event{Stage: "skills", Done: i, Total: len(pending), Level: "info", Message: sk.Name})
		it := r.state.Skills[sk.ID]
		if it == nil {
			it = &store.ItemState{}
			r.state.Skills[sk.ID] = it
		}
		if have[sk.Name] {
			conflict(it, "target skill name is already in use")
			r.res.Conflicts = append(r.res.Conflicts, "Skills: "+sk.Name+": "+it.Error)
			if err := r.save(); err != nil {
				return err
			}
			continue
		}
		pkg, err := r.st.ReadSkill(sk.ID)
		if err != nil {
			it.Status, it.Error = store.StatusFailed, "local copy missing: "+err.Error()
			r.fail("skill "+sk.Name, it.Error)
			if err := r.save(); err != nil {
				return err
			}
			continue
		}
		name := sk.Name
		sha, err := skillSHA(pkg)
		if err != nil {
			return err
		}
		if previous, ok := uploaded[name]; ok {
			if previous == sha {
				it.Status, it.SHA, it.Error = store.StatusDone, sha, ""
			} else {
				conflict(it, "another source skill has the same name and different files")
				r.res.Conflicts = append(r.res.Conflicts, "Skills: "+name+": "+it.Error)
			}
			if err := r.save(); err != nil {
				return err
			}
			continue
		}
		retry := false
		if err := r.item("skill "+name, it, sha, func() (string, error) {
			// An upload can take effect even when its reply is lost, and a
			// second upload of the same name is refused: look before retrying.
			if retry {
				if there, err := r.targetHasSkill(name, sha); err != nil || there {
					return "", err
				}
			}
			retry = true
			return "", r.api.UploadSkill(r.ctx, r.org, name+".skill", pkg)
		}); err != nil {
			return err
		}
		if it.Status == store.StatusDone {
			r.res.Skills++
			uploaded[name] = sha
		}
	}
	return nil
}

func (r *pushRun) targetHasSkill(name, sha string) (bool, error) {
	skills, err := r.api.ListSkills(r.ctx, r.org)
	if err != nil {
		return false, err
	}
	for _, s := range skills {
		if s.Name == name {
			pkg, err := r.api.DownloadSkill(r.ctx, r.org, s.ID)
			if err != nil {
				return false, err
			}
			remoteSHA, err := skillSHA(pkg)
			if err != nil {
				return false, err
			}
			if remoteSHA != sha {
				return false, fmt.Errorf("target skill contents differ")
			}
			return true, nil
		}
	}
	return false, nil
}
