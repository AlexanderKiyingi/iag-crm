package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/iag/crm/backend/internal/auth"
	"github.com/iag/crm/backend/internal/events"
	"github.com/iag/crm/backend/internal/journey"
	"github.com/iag/crm/backend/internal/models"
	"github.com/iag/crm/backend/internal/store"
	"github.com/alvor-technologies/iag-platform-go/apierr"
)

func (h *API) ListAccounts(c *gin.Context) {
	items, total, err := h.Repo.ListAccounts(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list accounts failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) GetAccount(c *gin.Context) {
	item, err := h.Repo.GetAccount(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get account failed")
		return
	}
	if !enforceOwner(c, item.Owner) {
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) CreateAccount(c *gin.Context) {
	if refuseCreditLimitInBody(c) {
		return
	}
	var in store.AccountInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Name == "" {
		badRequest(c, "name is required")
		return
	}
	// Accounts, quotes and campaigns are owner-scoped on read like every
	// other table here, but their creates never stamped the caller — a rep
	// who left Owner blank (the form says to) made a row they could not see.
	stampOwner(c, &in.Owner)
	var item models.Account
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.CreateAccount(ctx, in)
		if e != nil {
			return e
		}
		if h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, events.TypeAccountCreated, map[string]any{
				"account_id": item.ID, "name": item.Name, "owner": item.Owner,
			}, item.ID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrAccountCodeTaken) {
			apierr.JSONStatus(c, http.StatusConflict, "Another customer already has this code.")
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "create account failed")
		return
	}
	h.recordAudit(c, "AccountCreated", store.AuditDetail("account", item.ID, "created"))
	c.JSON(http.StatusCreated, item)
}

func (h *API) PatchAccount(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_accounts") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if refuseCreditLimitWrite(c, patch) {
		return
	}
	wasStatus := ""
	if _, ok := patch["status"]; ok {
		if before, err := h.Repo.GetAccount(c.Request.Context(), c.Param("id")); err == nil {
			wasStatus = before.Status
		}
	}
	item, err := h.Repo.PatchAccount(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrAccountCodeTaken) {
			apierr.JSONStatus(c, http.StatusConflict, "Another customer already has this code.")
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update account failed")
		return
	}
	if _, ok := patch["status"]; ok && h.Events != nil {
		if ev := accountLifecycleEvent(wasStatus, item.Status); ev != "" {
			h.Events.PublishCommercial(c.Request.Context(), ev, map[string]any{
				"account_id": item.ID, "name": item.Name, "status": item.Status, "dms_ref": item.DmsRef,
			}, item.ID)
		}
	}
	h.recordAudit(c, "AccountUpdated", store.AuditDetail("account", item.ID, "updated"))
	c.JSON(http.StatusOK, item)
}

func (h *API) DeleteAccount(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_accounts") {
		return
	}
	if err := h.Repo.DeleteAccount(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete account failed")
		return
	}
	if h.Events != nil {
		h.Events.PublishCommercial(c.Request.Context(), events.TypeAccountDeleted,
			map[string]any{"account_id": c.Param("id")}, c.Param("id"))
	}
	h.recordAudit(c, "AccountDeleted", store.AuditDetail("account", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) ListContacts(c *gin.Context) {
	items, total, err := h.Repo.ListContacts(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list contacts failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) GetContact(c *gin.Context) {
	item, err := h.Repo.GetContact(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get contact failed")
		return
	}
	if !enforceOwner(c, item.Owner) {
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) CreateContact(c *gin.Context) {
	var in store.ContactInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Name == "" || in.Email == "" {
		badRequest(c, "name and email are required")
		return
	}
	if strings.TrimSpace(in.Account) == "" && strings.TrimSpace(in.AccountID) == "" {
		badRequest(c, "account is required")
		return
	}
	stampOwner(c, &in.Owner)
	if !requireVocab(c, "status", in.Status, models.ContactStatuses) {
		return
	}
	var item models.Contact
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.CreateContact(ctx, in)
		if e != nil {
			return e
		}
		if h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, events.TypeContactCreated, map[string]any{
				"contact_id": item.ID, "name": item.Name, "account": item.Account,
			}, item.ID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "create contact failed")
		return
	}
	h.recordAudit(c, "ContactCreated", store.AuditDetail("contact", item.ID, "created"))
	// An inactive contact is one the operator has asked us to stop working; it
	// should not be dropped into a journey on the way in.
	if item.Status != models.ContactStatusInactive {
		_ = journey.AutoEnrollContact(c.Request.Context(), h.Repo, item.ID, item.Email, item.Name)
	}
	c.JSON(http.StatusCreated, item)
}

func (h *API) PatchContact(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_contacts") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !guardOwnerPatch(c, patch) || !patchVocab(c, patch, "status", models.ContactStatuses) {
		return
	}
	item, err := h.Repo.PatchContact(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update contact failed")
		return
	}
	h.recordAudit(c, "ContactUpdated", store.AuditDetail("contact", item.ID, "updated"))
	c.JSON(http.StatusOK, item)
}

func (h *API) ListLeads(c *gin.Context) {
	items, total, err := h.Repo.ListLeads(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list leads failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) GetLead(c *gin.Context) {
	item, err := h.Repo.GetLead(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get lead failed")
		return
	}
	if !enforceOwner(c, item.Owner) {
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) CreateLead(c *gin.Context) {
	var in store.LeadInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Name == "" || in.Email == "" {
		badRequest(c, "name and email are required")
		return
	}
	// Assignment rules / territories win over "stamp me as owner" when blank.
	if strings.TrimSpace(in.Owner) == "" {
		if matched, err := h.Repo.MatchAssignmentOwner(c.Request.Context(), in.Region, in.Segment, in.Score); err == nil && matched != "" {
			in.Owner = matched
		}
	}
	stampOwner(c, &in.Owner)
	if !requireVocab(c, "status", in.Status, models.LeadStatuses) ||
		!requireRange(c, "score", in.Score, 0, 100) ||
		!requireCurrency(c, &in.Currency) {
		return
	}
	item, err := h.Repo.CreateLead(c.Request.Context(), in)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "create lead failed")
		return
	}
	h.recordAudit(c, "LeadCreated", store.AuditDetail("lead", item.ID, "created"))
	h.tellOwner(c, "", item.Owner, "New lead for you", item.Name, item.Ref, "/crm?view=leads&")
	c.JSON(http.StatusCreated, item)
}

func (h *API) PatchLead(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_leads") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !guardOwnerPatch(c, patch) ||
		!patchVocab(c, patch, "status", models.LeadStatuses) ||
		!patchRange(c, patch, "score", 0, 100) ||
		!patchCurrency(c, patch) {
		return
	}
	before := h.ownerBefore(c, "crm_leads", patch)
	item, err := h.Repo.PatchLead(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update lead failed")
		return
	}
	h.recordAudit(c, "LeadUpdated", store.AuditDetail("lead", item.ID, "updated"))
	if _, ok := patch["owner"]; ok {
		h.tellOwner(c, before, item.Owner, "New lead for you", item.Name, item.Ref, "/crm?view=leads&")
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) ConvertLead(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_leads") {
		return
	}
	var in store.DealInput
	_ = bindJSONCoerced(c, &in)
	var item models.Deal
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.ConvertLead(ctx, c.Param("id"), in)
		if e != nil {
			return e
		}
		if h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, events.TypeLeadConverted, map[string]any{
				"lead_id": c.Param("id"), "deal_id": item.ID,
				// Readable labels for consumers that show the event (DMS
				// signals): the company and the new deal's number.
				"company": item.Account, "deal_ref": item.Ref,
			}, item.ID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		var converted *store.LeadConvertedError
		if errors.As(err, &converted) {
			apierr.JSONWith(c, http.StatusConflict, converted.Error(), gin.H{"deal_id": converted.DealID})
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "convert lead failed")
		return
	}
	h.recordAudit(c, "LeadConverted", store.AuditDetail("lead", c.Param("id"), "converted to deal "+item.ID))
	c.JSON(http.StatusCreated, item)
}

func (h *API) ListDeals(c *gin.Context) {
	items, total, err := h.Repo.ListDeals(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list deals failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) GetDeal(c *gin.Context) {
	item, err := h.Repo.GetDeal(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get deal failed")
		return
	}
	if !enforceOwner(c, item.Owner) {
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) CreateDeal(c *gin.Context) {
	var in store.DealInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Name == "" {
		badRequest(c, "name is required")
		return
	}
	stampOwner(c, &in.Owner)
	if !requireVocab(c, "stage", in.Stage, models.DealStages) ||
		!requireRange(c, "probability", in.Probability, 0, 100) ||
		!requireCurrency(c, &in.Currency) ||
		!validateDealCreateWorkspace(c, &in) {
		return
	}
	// In a transaction so a deal created already won and its commission
	// accrual commit together (store.afterDealWrite).
	var item models.Deal
	err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.CreateDeal(ctx, in)
		return e
	})
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "create deal failed")
		return
	}
	h.recordAudit(c, "DealCreated", store.AuditDetail("deal", item.ID, "created"))
	h.tellOwner(c, "", item.Owner, "New deal for you", item.Name, item.Ref, "/crm?view=opportunities&")
	c.JSON(http.StatusCreated, item)
}

func (h *API) PatchDeal(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_deals") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !guardOwnerPatch(c, patch) ||
		!patchVocab(c, patch, "stage", models.DealStages) ||
		!patchRange(c, patch, "probability", 0, 100) ||
		!patchCurrency(c, patch) ||
		!validateDealPatchWorkspace(c, patch) {
		return
	}
	before := h.ownerBefore(c, "crm_deals", patch)
	var item models.Deal
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.PatchDeal(ctx, c.Param("id"), patch)
		if e != nil {
			return e
		}
		// The won path publishes after external finance booking, so it can't be
		// part of this transaction; only the plain stage update is atomic here.
		if item.Stage != models.DealStageWon && h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, events.TypeDealUpdated, map[string]any{
				"deal_id": item.ID, "stage": item.Stage,
			}, item.ID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrDealARBooked) {
			apierr.JSONStatus(c, http.StatusConflict, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update deal failed")
		return
	}
	h.recordAudit(c, "DealUpdated", store.AuditDetail("deal", item.ID, "updated"))
	if _, ok := patch["owner"]; ok {
		h.tellOwner(c, before, item.Owner, "New deal for you", item.Name, item.Ref, "/crm?view=opportunities&")
	}
	if item.Stage == models.DealStageWon {
		item = h.finalizeDealWon(c, item)
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) SetDealStage(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_deals") {
		return
	}
	var in struct {
		Stage string `json:"stage"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.Stage == "" {
		badRequest(c, "stage is required")
		return
	}
	if !requireVocab(c, "stage", in.Stage, models.DealStages) {
		return
	}
	var item models.Deal
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.SetDealStage(ctx, c.Param("id"), in.Stage)
		if e != nil {
			return e
		}
		if item.Stage != models.DealStageWon && h.Events != nil {
			return h.Events.EnqueueCommercial(ctx, events.TypeDealUpdated, map[string]any{
				"deal_id": item.ID, "stage": item.Stage,
			}, item.ID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrDealARBooked) {
			apierr.JSONStatus(c, http.StatusConflict, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update stage failed")
		return
	}
	h.recordAudit(c, "DealStageChanged", store.AuditDetail("deal", item.ID, "stage="+in.Stage))
	if item.Stage == models.DealStageWon {
		item = h.finalizeDealWon(c, item)
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) ListQuotes(c *gin.Context) {
	items, total, err := h.Repo.ListQuotes(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list quotes failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) CreateQuote(c *gin.Context) {
	var in store.QuoteInput
	if err := bindJSONCoerced(c, &in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if strings.TrimSpace(in.Account) == "" && strings.TrimSpace(in.AccountID) == "" {
		badRequest(c, "account is required")
		return
	}
	if len(in.LineItems) > 0 {
		in.Total = models.QuoteLinesTotal(in.LineItems)
	}
	if in.Total == 0 {
		badRequest(c, "total is required (or provide line_items)")
		return
	}
	stampOwner(c, &in.Owner)
	item, err := h.Repo.CreateQuote(c.Request.Context(), in)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "create quote failed")
		return
	}
	c.JSON(http.StatusCreated, h.withCreditHoldWarning(c, item))
}

func (h *API) GetQuote(c *gin.Context) {
	item, err := h.Repo.GetQuote(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get quote failed")
		return
	}
	if !enforceOwner(c, item.Owner) {
		return
	}
	c.JSON(http.StatusOK, h.withCreditHoldWarning(c, item))
}

func (h *API) PatchQuote(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_quotes") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !h.guardQuoteApproval(c, c.Param("id"), patch) {
		return
	}
	before := ""
	if _, ok := patch["status"]; ok && h.Push != nil {
		if cur, err := h.Repo.GetQuote(c.Request.Context(), c.Param("id")); err == nil {
			before = cur.Status
		}
	}
	item, err := h.Repo.PatchQuote(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update quote failed")
		return
	}
	h.recordAudit(c, "QuoteUpdated", store.AuditDetail("quote", item.ID, "updated"))
	if _, ok := patch["status"]; ok {
		h.tellQuoteStatus(c, before, item)
	}
	c.JSON(http.StatusOK, h.withCreditHoldWarning(c, item))
}

func (h *API) ListActivities(c *gin.Context) {
	items, total, err := h.Repo.ListActivities(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list activities failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) CreateActivity(c *gin.Context) {
	var in store.ActivityInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Subject == "" {
		badRequest(c, "subject is required")
		return
	}
	stampOwner(c, &in.Owner)
	if !requireVocab(c, "status", in.Status, models.ActivityStatuses) {
		return
	}
	item, err := h.Repo.CreateActivity(c.Request.Context(), in)
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "create activity failed")
		return
	}
	h.recordAudit(c, "ActivityCreated", store.AuditDetail("activity", item.ID, "created"))
	h.tellOwner(c, "", item.Owner, "New activity for you", item.Subject, "", "/crm/activities")
	c.JSON(http.StatusCreated, item)
}

func (h *API) GetActivity(c *gin.Context) {
	item, err := h.Repo.GetActivity(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get activity failed")
		return
	}
	// Same boundary as ListActivities: the caller's own, or on their account.
	if !h.activityVisible(c, item) {
		notFound(c)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) ListTickets(c *gin.Context) {
	items, total, err := h.Repo.ListTickets(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list tickets failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) CreateTicket(c *gin.Context) {
	var in store.TicketInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Subject == "" {
		badRequest(c, "subject is required")
		return
	}
	if strings.TrimSpace(in.Account) == "" && strings.TrimSpace(in.AccountID) == "" {
		badRequest(c, "account is required")
		return
	}
	stampOwner(c, &in.Owner)
	if !requireVocab(c, "status", in.Status, models.TicketStatuses) ||
		!requireVocab(c, "priority", in.Priority, models.TicketPriorities) ||
		!requireVocab(c, "channel", in.Channel, models.TicketChannels) {
		return
	}
	var item models.Ticket
	if err := h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
		var e error
		item, e = h.Repo.CreateTicket(ctx, in)
		if e != nil {
			return e
		}
		if h.Events != nil {
			if e := h.Events.EnqueueCommercial(ctx, events.TypeTicketCreated, map[string]any{
				"ticket_id": item.ID, "subject": item.Subject,
			}, item.ID); e != nil {
				return e
			}
			// Notify the support desk. Enqueued in the same transaction so the
			// alert commits with the ticket, but best-effort: PublishAlert logs
			// rather than returning, so a bus problem never fails the write.
			h.Events.PublishAlert(ctx, "", events.DefaultNotifyRecipient(), "crm.alert", map[string]string{
				"Title": "New support ticket: " + item.Subject,
				"Body":  "Ticket " + item.ID + " was created: " + item.Subject,
			}, item.ID)
		}
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "create ticket failed")
		return
	}
	h.recordAudit(c, "TicketCreated", store.AuditDetail("ticket", item.ID, "created"))
	h.tellOwner(c, "", item.Owner, "New case for you", item.Subject, item.Ref, "/crm/cases?")
	c.JSON(http.StatusCreated, item)
}

func (h *API) PatchTicket(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_tickets") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !guardOwnerPatch(c, patch) ||
		!patchVocab(c, patch, "status", models.TicketStatuses) ||
		!patchVocab(c, patch, "priority", models.TicketPriorities) ||
		!patchVocab(c, patch, "channel", models.TicketChannels) {
		return
	}
	before := h.ownerBefore(c, "crm_tickets", patch)
	item, err := h.Repo.PatchTicket(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update ticket failed")
		return
	}
	h.recordAudit(c, "TicketUpdated", store.AuditDetail("ticket", item.ID, "updated"))
	if _, ok := patch["owner"]; ok {
		h.tellOwner(c, before, item.Owner, "New case for you", item.Subject, item.Ref, "/crm/cases?")
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) GetTicket(c *gin.Context) {
	item, err := h.Repo.GetTicket(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get ticket failed")
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) ListCampaigns(c *gin.Context) {
	items, total, err := h.Repo.ListCampaigns(c.Request.Context(), scopedListOpts(c))
	if err != nil {
		apierr.JSONStatus(c, http.StatusInternalServerError, "list campaigns failed")
		return
	}
	paginated(c, items, total)
}

func (h *API) CreateCampaign(c *gin.Context) {
	var in store.CampaignInput
	if err := bindJSONCoerced(c, &in); err != nil || in.Name == "" {
		badRequest(c, "name is required")
		return
	}
	stampOwner(c, &in.Owner)
	item, err := h.Repo.CreateCampaign(c.Request.Context(), in)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "create campaign failed")
		return
	}
	c.JSON(http.StatusCreated, item)
}

func (h *API) GetCampaign(c *gin.Context) {
	item, err := h.Repo.GetCampaign(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "get campaign failed")
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) PatchCampaign(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_campaigns") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if raw, ok := patch["status"].(string); ok {
		next := models.NormalizeCampaignStatus(raw)
		if next == models.CampaignStatusApproved {
			if !auth.HasPerm(c, "campaigns.approve") && !auth.HasPerm(c, "admin.update") {
				apierr.JSONStatus(c, http.StatusForbidden, "CEO approval required to approve campaigns")
				return
			}
		}
	}
	before, _ := h.Repo.GetCampaign(c.Request.Context(), c.Param("id"))
	item, err := h.Repo.PatchCampaign(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		if errors.Is(err, store.ErrConflict) {
			apierr.JSONStatus(c, http.StatusConflict, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update campaign failed")
		return
	}
	if h.Events != nil &&
		models.NormalizeCampaignStatus(before.Status) != models.CampaignStatusLive &&
		models.NormalizeCampaignStatus(item.Status) == models.CampaignStatusLive {
		_ = h.Repo.WithinTx(c.Request.Context(), func(ctx context.Context) error {
			return h.Events.EnqueueCommercial(ctx, events.TypeCampaignLaunched, map[string]any{
				"campaign_id": item.ID, "name": item.Name,
			}, item.ID)
		})
	}
	h.recordAudit(c, "CampaignUpdated", store.AuditDetail("campaign", item.ID, "updated"))
	c.JSON(http.StatusOK, item)
}

func (h *API) DeleteDeal(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_deals") {
		return
	}
	if err := h.Repo.DeleteDeal(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete deal failed")
		return
	}
	h.recordAudit(c, "DealDeleted", store.AuditDetail("deal", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) DeleteLead(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_leads") {
		return
	}
	if err := h.Repo.DeleteLead(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete lead failed")
		return
	}
	h.recordAudit(c, "LeadDeleted", store.AuditDetail("lead", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) DeleteQuote(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_quotes") {
		return
	}
	if err := h.Repo.DeleteQuote(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete quote failed")
		return
	}
	h.recordAudit(c, "QuoteDeleted", store.AuditDetail("quote", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) DeleteTicket(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_tickets") {
		return
	}
	if err := h.Repo.DeleteTicket(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete ticket failed")
		return
	}
	h.recordAudit(c, "TicketDeleted", store.AuditDetail("ticket", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) DeleteCampaign(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_campaigns") {
		return
	}
	if err := h.Repo.DeleteCampaign(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete campaign failed")
		return
	}
	h.recordAudit(c, "CampaignDeleted", store.AuditDetail("campaign", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

func (h *API) PatchActivity(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_activities") {
		return
	}
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if !guardOwnerPatch(c, patch) || !patchVocab(c, patch, "status", models.ActivityStatuses) {
		return
	}
	before := h.ownerBefore(c, "crm_activities", patch)
	item, err := h.Repo.PatchActivity(c.Request.Context(), c.Param("id"), patch)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notFound(c)
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			badRequest(c, err.Error())
			return
		}
		apierr.JSONStatus(c, http.StatusInternalServerError, "update activity failed")
		return
	}
	h.recordAudit(c, "ActivityUpdated", store.AuditDetail("activity", item.ID, "updated"))
	if _, ok := patch["owner"]; ok {
		h.tellOwner(c, before, item.Owner, "New activity for you", item.Subject, "", "/crm/activities")
	}
	c.JSON(http.StatusOK, item)
}

func (h *API) DeleteActivity(c *gin.Context) {
	if !h.ownerMayWrite(c, "crm_activities") {
		return
	}
	if err := h.Repo.DeleteActivity(c.Request.Context(), c.Param("id")); err != nil {
		deleteFailed(c, err, "delete activity failed")
		return
	}
	h.recordAudit(c, "ActivityDeleted", store.AuditDetail("activity", c.Param("id"), "deleted"))
	c.Status(http.StatusNoContent)
}

// accountLifecycleEvent names the event for a status change into or out of
// inactive, or "" when the change is neither.
func accountLifecycleEvent(from, to string) string {
	wasInactive := strings.EqualFold(strings.TrimSpace(from), models.AccountStatusInactive)
	isInactive := strings.EqualFold(strings.TrimSpace(to), models.AccountStatusInactive)
	switch {
	case !wasInactive && isInactive:
		return events.TypeAccountDeactivated
	case wasInactive && !isInactive:
		return events.TypeAccountReactivated
	}
	return ""
}
