package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/iag/crm/backend/internal/store"
)

// Module records are the generic, CRM-owned store for lightweight modules
// (products, services, solutions, projects, documents, …) that have no
// dedicated table. The module name is taken from the path so one handler set
// serves every such module.
//
// Two kinds of module:
//
//   - Shared modules are workspace configuration every rep reads: the price
//     list quotes are built from, and the custom field definitions record
//     pages render. They are not owner-scoped on read (a rep who saw only
//     rows carrying their own email saw an empty price list), and a scoped
//     caller (sales rep) may not create, change or delete them.
//   - Every other module is owned like any CRM record: the creator is
//     stamped on a blank owner (rows used to be written with owner "", which
//     a rep's scoped list never matched, so a rep's own documents vanished),
//     a rep reads and writes only their own rows, and cannot hand a row to
//     someone else.

// sharedModules are read by everyone and written only by unscoped callers.
var sharedModules = map[string]bool{
	"products":      true,
	"custom-fields": true,
}

// IsSharedModule reports whether a module is workspace-wide configuration.
func IsSharedModule(module string) bool { return sharedModules[module] }

// moduleWriteAllowed aborts with 403 when a scoped caller writes a shared
// module, and runs the owner check for any other module. False means it aborted.
func (h *API) moduleWriteAllowed(c *gin.Context, module string, existing bool) bool {
	if IsSharedModule(module) {
		if callerIsScoped(c) {
			apierr.JSONStatus(c, http.StatusForbidden, "only a sales manager or administrator can change "+module)
			return false
		}
		return true
	}
	if existing {
		return h.ownerMayWrite(c, "crm_module_records")
	}
	return true
}

// moduleOwner settles the owner a write stores: a blank owner becomes the
// caller, and a scoped caller always writes their own email.
func moduleOwner(c *gin.Context, module string, owner *string) {
	if IsSharedModule(module) {
		return
	}
	if callerIsScoped(c) {
		if email := callerEmail(c); email != "" {
			*owner = email
		}
		return
	}
	stampOwner(c, owner)
}

func (h *API) ModuleRecordsList(c *gin.Context) {
	module := c.Param("module")
	opts := scopedListOpts(c)
	if IsSharedModule(module) {
		opts.ScopeOwner = ""
	}
	items, total, err := h.Repo.ListModuleRecords(c.Request.Context(), module, opts)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list records failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) ModuleRecordGet(c *gin.Context) {
	module := c.Param("module")
	item, err := h.Repo.GetModuleRecord(c.Request.Context(), module, c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get record failed")
		return
	}
	if !IsSharedModule(module) && !enforceOwner(c, item.Owner) {
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) ModuleRecordCreate(c *gin.Context) {
	module := c.Param("module")
	var in store.ModuleRecordInput
	if err := bindJSONCoerced(c, &in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if in.Name == "" {
		badRequest(c, "name is required")
		return
	}
	if !h.moduleWriteAllowed(c, module, false) {
		return
	}
	moduleOwner(c, module, &in.Owner)
	item, err := h.Repo.CreateModuleRecord(c.Request.Context(), module, in)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "create record failed")
		return
	}
	h.recordAudit(c, "ModuleRecordCreated", store.AuditDetail(module, h.auditLabel(c, module, item.ID), "created"))
	c.JSON(http.StatusCreated, item)
}

func (h *API) ModuleRecordPatch(c *gin.Context) {
	module := c.Param("module")
	var in store.ModuleRecordInput
	if err := bindJSONCoerced(c, &in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !h.moduleWriteAllowed(c, module, true) {
		return
	}
	moduleOwner(c, module, &in.Owner)
	item, err := h.Repo.UpdateModuleRecord(c.Request.Context(), module, c.Param("id"), in)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update record failed")
		return
	}
	h.recordAudit(c, "ModuleRecordUpdated", store.AuditDetail(module, h.auditLabel(c, module, item.ID), "updated"))
	c.JSON(http.StatusOK, item)
}

func (h *API) ModuleRecordDelete(c *gin.Context) {
	module := c.Param("module")
	id := c.Param("id")
	if !h.moduleWriteAllowed(c, module, true) {
		return
	}
	label := h.auditLabel(c, module, id) // read before the row is gone
	if err := h.Repo.DeleteModuleRecord(c.Request.Context(), module, id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "delete record failed")
		return
	}
	h.recordAudit(c, "ModuleRecordDeleted", store.AuditDetail(module, label, "deleted"))
	c.Status(http.StatusNoContent)
}
