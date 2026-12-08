package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/storage"
)

type confirmedEdit struct {
	config.Edit
	Confirmed bool `json:"confirmed"`
}
type confirmedTarget struct {
	ExpectedID       string `json:"expected_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	Confirmed        bool   `json:"confirmed"`
}

func confirm(c *gin.Context, confirmed bool) bool {
	if !confirmed {
		c.AbortWithStatusJSON(400, gin.H{"error": "confirm comparison and impact before submitting"})
		return false
	}
	return true
}
func pathKey(c *gin.Context) config.Key {
	return config.Key{Namespace: c.Param("namespace"), Group: c.Param("group"), Name: c.Param("name")}
}
func integer(c *gin.Context, name string, fallback int64) (int64, error) {
	raw := c.Query(name)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%w: invalid %s", config.ErrInvalid, name)
	}
	return v, nil
}
func (s *Server) configRoutes(a *gin.RouterGroup) {
	a.POST("/configs/batch-delete", func(c *gin.Context) { s.batchConfigs(c, false) })
	a.POST("/configs/batch-move", func(c *gin.Context) { s.batchConfigs(c, true) })
	a.POST("/namespaces", func(c *gin.Context) {
		var b struct {
			Name string `json:"name"`
		}
		if !bind(c, &b) {
			return
		}
		auditDetails(c, b.Name, nil)
		err := s.store.CreateNamespace(c.Request.Context(), b.Name)
		s.respond(c, gin.H{"name": b.Name}, err)
	})
	a.DELETE("/namespaces/:namespace", func(c *gin.Context) {
		var b struct {
			Confirmed bool `json:"confirmed"`
		}
		if !bind(c, &b) || !confirm(c, b.Confirmed) {
			return
		}
		s.respond(c, gin.H{"deleted": true}, s.store.DeleteNamespace(c.Request.Context(), c.Param("namespace")))
	})
	a.GET("/namespaces/:namespace/groups", s.groups)
	a.POST("/namespaces/:namespace/groups", func(c *gin.Context) {
		var b struct {
			Name string `json:"name"`
		}
		if !bind(c, &b) {
			return
		}
		auditDetails(c, c.Param("namespace")+" / "+b.Name, nil)
		err := s.store.CreateGroup(c.Request.Context(), c.Param("namespace"), b.Name)
		s.respond(c, gin.H{"name": b.Name}, err)
	})
	a.DELETE("/namespaces/:namespace/groups/:group", func(c *gin.Context) {
		var b struct {
			Confirmed bool `json:"confirmed"`
		}
		if !bind(c, &b) || !confirm(c, b.Confirmed) {
			return
		}
		s.respond(c, gin.H{"deleted": true}, s.store.DeleteGroup(c.Request.Context(), c.Param("namespace"), c.Param("group")))
	})
	base := "/namespaces/:namespace/groups/:group/configs"
	a.GET(base, func(c *gin.Context) {
		limit, err := integer(c, "limit", 100)
		if err != nil {
			s.respond(c, nil, err)
			return
		}
		v, err := s.store.List(c.Request.Context(), c.Param("namespace"), c.Param("group"), c.Query("after"), int(limit))
		s.respond(c, v, err)
	})
	a.GET(base+"/:name", func(c *gin.Context) {
		v, err := s.store.Snapshot(c.Request.Context(), pathKey(c))
		if err == nil {
			auditDetails(c, "", map[string]any{"config_id": v.ID, "global_version": v.GlobalVersion})
		}
		s.respond(c, v, err)
	})
	a.PUT(base+"/:name", func(c *gin.Context) {
		var b confirmedEdit
		if !bindStrict(c, &b) || !confirm(c, b.Confirmed) {
			return
		}
		if b.Target == "beta" {
			if a := auditRecord(c); a != nil {
				a.Action = "config.beta.save"
			}
		}
		auditDetails(c, "", map[string]any{"format": b.Format, "target": b.Target})
		m, err := s.store.Save(c.Request.Context(), pathKey(c), b.Edit)
		s.mutated(c, "save", m, err)
	})
	a.DELETE(base+"/:name", func(c *gin.Context) {
		var b confirmedTarget
		if !bind(c, &b) || !confirm(c, b.Confirmed) {
			return
		}
		m, err := s.store.Delete(c.Request.Context(), pathKey(c), b.ExpectedID, b.ExpectedRevision)
		s.mutated(c, "delete", m, err)
	})
	a.PUT(base+"/:name/rules", func(c *gin.Context) {
		var b struct {
			confirmedTarget
			Rules  []config.Rule `json:"rules"`
			Source int64         `json:"source_version"`
		}
		if !bindStrict(c, &b) || !confirm(c, b.Confirmed) {
			return
		}
		rules := make([]map[string]any, 0, min(len(b.Rules), 100))
		for _, rule := range b.Rules[:min(len(b.Rules), 100)] {
			rules = append(rules, map[string]any{"id": auditText(rule.ID, 36), "name": auditText(rule.Name, 128), "enabled": rule.Enabled, "condition_count": len(rule.Conditions)})
		}
		auditDetails(c, "", map[string]any{"rules": rules, "rule_count": len(b.Rules), "source_version": b.Source})
		m, err := s.store.SetRules(c.Request.Context(), pathKey(c), b.ExpectedID, b.ExpectedRevision, b.Rules, b.Source)
		s.mutated(c, "rules", m, err)
	})
	a.POST(base+"/:name/simulate", func(c *gin.Context) {
		var b struct {
			Tags map[string]string `json:"tags"`
		}
		if !bind(c, &b) {
			return
		}
		if err := config.ValidateTags(b.Tags); err != nil {
			s.respond(c, nil, err)
			return
		}
		state, err := s.store.Snapshot(c.Request.Context(), pathKey(c))
		if err != nil {
			s.respond(c, nil, err)
			return
		}
		s.respond(c, config.Resolve(state, b.Tags), nil)
	})
	a.GET(base+"/:name/versions", func(c *gin.Context) {
		before, err := integer(c, "before", 0)
		if err != nil {
			s.respond(c, nil, err)
			return
		}
		limit, err := integer(c, "limit", 100)
		if err != nil {
			s.respond(c, nil, err)
			return
		}
		v, err := s.store.History(c.Request.Context(), pathKey(c), before, int(limit))
		s.respond(c, v, err)
	})
	a.GET(base+"/:name/versions/:version", func(c *gin.Context) {
		number, err := strconv.ParseInt(c.Param("version"), 10, 64)
		if err != nil || number < 1 {
			s.respond(c, nil, fmt.Errorf("%w: invalid version", config.ErrInvalid))
			return
		}
		auditDetails(c, "", map[string]any{"version": number})
		v, err := s.store.Version(c.Request.Context(), pathKey(c), number)
		s.respond(c, v, err)
	})
	for _, action := range []string{"rollback", "promote"} {
		a.POST(base+"/:name/"+action, func(c *gin.Context) {
			var b struct {
				confirmedTarget
				Source int64 `json:"source_version"`
			}
			if !bindStrict(c, &b) || !confirm(c, b.Confirmed) {
				return
			}
			target := ""
			if action == "promote" {
				target = "beta"
			}
			auditDetails(c, "", map[string]any{"source_version": b.Source})
			m, err := s.store.CopyVersion(c.Request.Context(), pathKey(c), b.ExpectedID, b.ExpectedRevision, b.Source, target, action == "rollback")
			s.mutated(c, action, m, err)
		})
	}
}
func (s *Server) mutated(c *gin.Context, action string, m config.Mutation, err error) {
	if err == nil {
		if a := auditRecord(c); a != nil {
			var details map[string]any
			if len(a.Details) > 0 {
				_ = json.Unmarshal(a.Details, &details)
			}
			if details == nil {
				details = map[string]any{}
			}
			details["changed"] = m.Changed
			if m.State != nil {
				details["config_id"] = m.State.ID
				details["global_version"] = m.State.GlobalVersion
			}
			auditDetails(c, "", details)
		}
	}
	if err == nil && m.Changed {
		if s.hub != nil {
			s.hub.Wake()
		}
		slog.Info("configuration changed", "user_id", currentUser(c).ID, "action", action, "id", m.State.ID, "key", m.State.Key, "revision", m.State.Revision, "sequence", m.Sequence)
	}
	s.respond(c, m, err)
}
func queryTags(c *gin.Context) (map[string]string, error) {
	tags := map[string]string{}
	if raw := c.Query("tags"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &tags); err != nil {
			return nil, fmt.Errorf("%w: tags must be a JSON string map", config.ErrInvalid)
		}
	}
	return tags, nil
}
func (s *Server) clientGet(c *gin.Context) {
	k := config.Key{Namespace: c.DefaultQuery("namespace", "public"), Group: c.DefaultQuery("group", "DEFAULT_GROUP"), Name: c.Query("name")}
	if err := k.Validate(); err != nil {
		s.respond(c, nil, err)
		return
	}
	if !s.clientAllowed(c, k.Namespace, k.Group) {
		s.respond(c, nil, storage.ErrForbidden)
		return
	}
	tags, err := queryTags(c)
	if err != nil {
		s.respond(c, nil, err)
		return
	}
	value, err := s.ClientConfig(c.Request.Context(), k, tags)
	if err == nil && value.Deleted {
		c.JSON(404, value)
		return
	}
	s.respond(c, value, err)
}

// ClientConfig resolves the effective snapshot for either client transport.
func (s *Server) ClientConfig(ctx context.Context, k config.Key, tags map[string]string) (config.Effective, error) {
	if err := k.Validate(); err != nil {
		return config.Effective{}, err
	}
	if err := config.ValidateTags(tags); err != nil {
		return config.Effective{}, err
	}
	var state *config.State
	var err error
	var sequence int64
	if s.hub != nil {
		state, sequence, err = s.hub.Current(ctx, k)
	} else {
		state, sequence, err = s.store.Current(ctx, k)
	}
	if errors.Is(err, config.ErrNotFound) {
		return config.Effective{Key: k, Sequence: sequence, Deleted: true}, nil
	}
	if err != nil {
		return config.Effective{}, err
	}
	return config.Resolve(state, tags), nil
}
