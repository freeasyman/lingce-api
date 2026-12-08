package customer

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/customercontact"
)

type Service struct {
	store *Store
}

func NewService(store *Store) *Service {
	return &Service{store: store}
}

// Customer Services

// ListCustomers retrieves a paginated list of customers
func (s *Service) ListCustomers(ctx context.Context, req CustomerListRequest) ([]*CustomerResponse, int, error) {
	// Set default pagination
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	if req.PageSize > 100 {
		req.PageSize = 100
	}

	customers, total, err := s.store.ListCustomers(ctx, req)
	if err != nil {
		return nil, 0, err
	}

	responses := make([]*CustomerResponse, len(customers))
	for i, c := range customers {
		responses[i] = toCustomerResponse(c)
	}

	if len(responses) > 0 {
		ids := make([]int64, 0, len(responses))
		for _, r := range responses {
			ids = append(ids, r.ID)
		}
		if err := s.populateContactIdentities(ctx, responses); err != nil {
			return nil, 0, err
		}
		interMap, interErr := s.store.LatestCustomerInteractions(ctx, ids)
		encMap, encErr := s.store.LatestEncounters(ctx, ids)
		if interErr == nil || encErr == nil {
			for _, r := range responses {
				r.RecentInteractions = mergeRecentInteractions(r.ID, interMap, encMap)
			}
		}
	}

	return responses, total, nil
}

func (s *Service) SearchCandidates(ctx context.Context, tenantID int64, keyword string, limit int) ([]*CustomerResponse, error) {
	items, err := s.store.SearchCandidates(ctx, tenantID, keyword, limit)
	if err != nil {
		return nil, err
	}
	result := make([]*CustomerResponse, len(items))
	for i, item := range items {
		result[i] = toCustomerResponse(item)
	}
	if err := s.populateContactIdentities(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

// GetCustomerStats retrieves customer statistics
func (s *Service) GetCustomerStats(ctx context.Context, tenantID *int64) (*CustomerStatsResponse, error) {
	return s.store.GetCustomerStats(ctx, tenantID)
}

// GetCustomerByID retrieves a customer by ID
func (s *Service) GetCustomerByID(ctx context.Context, id int64) (*CustomerResponse, error) {
	customer, err := s.store.GetCustomerByID(ctx, id)
	if err != nil {
		return nil, err
	}

	resp := toCustomerResponse(customer)
	if resp == nil {
		return nil, fmt.Errorf("customer not found")
	}

	if customer.AssignedTo != nil && *customer.AssignedTo > 0 {
		var assignedName string
		if err := s.store.pool.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(full_name, ''), NULLIF(name, ''), phone, '')
			FROM employees
			WHERE id = $1
		`, *customer.AssignedTo).Scan(&assignedName); err == nil && strings.TrimSpace(assignedName) != "" {
			resp.AssignedToName = &assignedName
		}
	}

	interactionReq := InteractionListRequest{
		CustomerID: id,
		Page:       1,
		PageSize:   20,
	}
	interactions, _, err := s.store.ListCustomerInteractions(ctx, interactionReq)
	if err == nil {
		employeeIDs := make([]int64, 0, len(interactions))
		seen := map[int64]struct{}{}
		for _, item := range interactions {
			if item != nil && item.EmployeeID > 0 {
				if _, ok := seen[item.EmployeeID]; !ok {
					seen[item.EmployeeID] = struct{}{}
					employeeIDs = append(employeeIDs, item.EmployeeID)
				}
			}
		}
		employeeNameMap := map[int64]string{}
		if len(employeeIDs) > 0 {
			rows, queryErr := s.store.pool.Query(ctx, `
				SELECT id, COALESCE(NULLIF(full_name, ''), NULLIF(name, ''), phone, '')
				FROM employees
				WHERE id = ANY($1)
			`, employeeIDs)
			if queryErr == nil {
				defer rows.Close()
				for rows.Next() {
					var employeeID int64
					var employeeName string
					if scanErr := rows.Scan(&employeeID, &employeeName); scanErr == nil {
						employeeNameMap[employeeID] = employeeName
					}
				}
			}
		}

		resp.RecentInteractions = make([]CustomerInteractionSummary, 0, len(interactions))
		for _, item := range interactions {
			if item == nil {
				continue
			}
			summary := CustomerInteractionSummary{
				ID:              item.ID,
				InteractionType: item.Type,
				Direction:       &item.Direction,
				ContentSummary:  item.Content,
				CreatedAt:       stringPtr(item.CreatedAt.Format("2006-01-02T15:04:05Z07:00")),
				OccurredAt:      stringPtr(item.InteractedAt.Format("2006-01-02T15:04:05Z07:00")),
			}
			if name, ok := employeeNameMap[item.EmployeeID]; ok && strings.TrimSpace(name) != "" {
				summary.StaffName = &name
			}
			resp.RecentInteractions = append(resp.RecentInteractions, summary)
		}
	}

	// Merge the latest visit fact (external HIS encounters) into recent interactions.
	if encMap, encErr := s.store.LatestEncounters(ctx, []int64{id}); encErr == nil {
		if e, ok := encMap[id]; ok {
			resp.RecentInteractions = append(resp.RecentInteractions, encounterInteractionSummary(e))
		}
	}
	sortRecentInteractions(resp.RecentInteractions)

	if err := s.populateContactIdentities(ctx, []*CustomerResponse{resp}); err != nil {
		return nil, err
	}
	s.loadCustomerIdentifiers(ctx, customer.TenantID, id, resp)
	// 事实驱动的经营阶段：读详情时按 HIS 订单/就诊事实只升级不降级。
	if status, stage, err := s.store.ApplyResolvedStage(ctx, customer.TenantID, id, resp.Status, resp.LifecycleStage); err == nil {
		resp.Status = status
		resp.LifecycleStage = stage
	}

	// External source identity (HIS import): source system and source patient number.
	if extRows, extErr := s.store.pool.Query(ctx, `
		SELECT source_system, source_patient_id, COALESCE(match_method, ''), updated_at
		FROM external_data_source_identities
		WHERE customer_id = $1
		ORDER BY id DESC
	`, id); extErr == nil {
		defer extRows.Close()
		resp.ExternalIdentities = make([]ExternalIdentityResponse, 0, 2)
		for extRows.Next() {
			var ext ExternalIdentityResponse
			var updated time.Time
			if scanErr := extRows.Scan(&ext.SourceSystem, &ext.SourcePatientID, &ext.MatchMethod, &updated); scanErr == nil {
				t := updated.Format("2006-01-02T15:04:05Z07:00")
				ext.UpdatedAt = &t
				resp.ExternalIdentities = append(resp.ExternalIdentities, ext)
			}
		}
	}

	var (
		followType   string
		followStatus string
		scheduledAt  *string
		completedAt  *string
	)
	if err := s.store.pool.QueryRow(ctx, `
		SELECT COALESCE(type, ''), COALESCE(status, ''), 
		       CASE WHEN scheduled_at IS NOT NULL THEN to_char(scheduled_at, 'YYYY-MM-DD"T"HH24:MI:SSOF') ELSE NULL END,
		       CASE WHEN completed_at IS NOT NULL THEN to_char(completed_at, 'YYYY-MM-DD"T"HH24:MI:SSOF') ELSE NULL END
		FROM customer_follow_ups
		WHERE customer_id = $1
		ORDER BY COALESCE(scheduled_at, completed_at, created_at) DESC, id DESC
		LIMIT 1
	`, id).Scan(&followType, &followStatus, &scheduledAt, &completedAt); err == nil {
		parts := make([]string, 0, 3)
		if strings.TrimSpace(followType) != "" {
			parts = append(parts, followType)
		}
		if strings.TrimSpace(followStatus) != "" {
			parts = append(parts, followStatus)
		}
		if completedAt != nil && strings.TrimSpace(*completedAt) != "" {
			parts = append(parts, "已完成")
		} else if scheduledAt != nil && strings.TrimSpace(*scheduledAt) != "" {
			parts = append(parts, "待跟进")
		}
		if len(parts) > 0 {
			statusText := strings.Join(parts, " · ")
			resp.LatestFollowUpStatus = &statusText
		}
	}

	return resp, nil
}

// CreateCustomer creates a new customer
func (s *Service) CreateCustomer(ctx context.Context, tenantID, createdBy int64, req CreateCustomerRequest) (*CustomerResponse, error) {
	// Validate request
	if req.Name == "" {
		return nil, fmt.Errorf("name is required")
	}
	if req.Phone != nil {
		trimmed := strings.TrimSpace(*req.Phone)
		if trimmed == "" {
			req.Phone = nil
		} else {
			req.Phone = &trimmed
		}
	}
	if req.Email != nil {
		trimmed := strings.ToLower(strings.TrimSpace(*req.Email))
		if trimmed == "" {
			req.Email = nil
		} else {
			req.Email = &trimmed
		}
	}
	if req.Notes != nil {
		trimmed := strings.TrimSpace(*req.Notes)
		if trimmed == "" {
			req.Notes = nil
		} else {
			req.Notes = &trimmed
		}
	}
	if req.Phone != nil || req.Email != nil {
		existing, err := s.store.FindDuplicateCustomers(ctx, &tenantID, req.Phone, req.Email)
		if err != nil {
			return nil, err
		}
		if len(existing) > 0 {
			return toCustomerResponse(existing[0]), nil
		}
	}

	customer, err := s.store.CreateCustomer(ctx, tenantID, createdBy, req)
	if err != nil {
		return nil, err
	}

	return toCustomerResponse(customer), nil
}

// UpdateCustomer updates a customer
func (s *Service) UpdateCustomer(ctx context.Context, tenantID, id int64, req UpdateCustomerRequest) (*CustomerResponse, error) {
	customer, err := s.store.UpdateCustomer(ctx, id, req)
	if err != nil {
		return nil, err
	}
	if req.MRN != nil {
		if err := s.store.UpdateCustomerMRN(ctx, tenantID, id, *req.MRN); err != nil {
			return nil, err
		}
	}
	resp := toCustomerResponse(customer)
	s.loadCustomerIdentifiers(ctx, tenantID, id, resp)
	return resp, nil
}

// loadCustomerIdentifiers 读取客户详情需要的身份证号与病案号。
// 身份证号只在客户详情接口返回，列表不返回，避免不必要扩散。
func (s *Service) loadCustomerIdentifiers(ctx context.Context, tenantID, customerID int64, resp *CustomerResponse) {
	if resp == nil {
		return
	}
	if resp.ExtraData != nil {
		if value, ok := resp.ExtraData["id_card"].(string); ok {
			resp.IDCard = strings.TrimSpace(value)
		}
	}
	_ = s.store.pool.QueryRow(ctx, `
		SELECT value FROM patient_identifiers
		WHERE tenant_id=$1 AND customer_id=$2 AND identifier_type='mrn' AND status='active'
		ORDER BY issued_at DESC, id DESC LIMIT 1`, tenantID, customerID).Scan(&resp.MRN)
}

// DeleteCustomer deletes a customer.
func (s *Service) DeleteCustomer(ctx context.Context, id int64) error {
	return s.store.DeleteCustomer(ctx, id)
}

// MarkCustomerConverted marks a customer as converted
func (s *Service) MarkCustomerConverted(ctx context.Context, id int64) error {
	return s.store.MarkCustomerConverted(ctx, id)
}

// AddCustomerIdentity adds a customer identity
func (s *Service) AddCustomerIdentity(ctx context.Context, customerID int64, req AddIdentityRequest) (*CustomerIdentity, error) {
	// Validate request
	if strings.TrimSpace(req.Channel) == "" {
		return nil, fmt.Errorf("channel is required")
	}
	req.Channel = customercontact.NormalizeChannel(req.Channel)
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	if req.Nickname != nil {
		nickname := strings.TrimSpace(*req.Nickname)
		req.Nickname = &nickname
	}
	if req.ChannelID == "" && (req.Nickname == nil || strings.TrimSpace(*req.Nickname) == "") {
		return nil, fmt.Errorf("account or nickname is required")
	}

	return s.store.AddCustomerIdentity(ctx, customerID, req)
}

// ListCustomerInteractions retrieves a paginated list of customer interactions
func (s *Service) ListCustomerInteractions(ctx context.Context, req InteractionListRequest) ([]*InteractionResponse, int, error) {
	// Set default pagination
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	if req.PageSize > 100 {
		req.PageSize = 100
	}

	interactions, total, err := s.store.ListCustomerInteractions(ctx, req)
	if err != nil {
		return nil, 0, err
	}

	responses := make([]*InteractionResponse, len(interactions))
	for i, ci := range interactions {
		responses[i] = toInteractionResponse(ci)
	}

	return responses, total, nil
}

// CreateCustomerInteraction creates a customer interaction
func (s *Service) CreateCustomerInteraction(ctx context.Context, customerID, tenantID, employeeID int64, req CreateInteractionRequest) (*InteractionResponse, error) {
	// Validate request
	if req.Type == "" {
		return nil, fmt.Errorf("type is required")
	}
	if req.Direction == "" {
		return nil, fmt.Errorf("direction is required")
	}

	interaction, err := s.store.CreateCustomerInteraction(ctx, customerID, tenantID, employeeID, req)
	if err != nil {
		return nil, err
	}

	return toInteractionResponse(interaction), nil
}

// ListCustomerFollowUps retrieves a paginated list of customer follow-ups
func (s *Service) ListCustomerFollowUps(ctx context.Context, req FollowUpListRequest) ([]*FollowUpResponse, int, error) {
	// Set default pagination
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	if req.PageSize > 100 {
		req.PageSize = 100
	}

	followUps, total, err := s.store.ListCustomerFollowUps(ctx, req)
	if err != nil {
		return nil, 0, err
	}

	responses := make([]*FollowUpResponse, len(followUps))
	for i, cf := range followUps {
		responses[i] = toFollowUpResponse(cf)
	}

	return responses, total, nil
}

// CreateCustomerFollowUp creates a customer follow-up
func (s *Service) CreateCustomerFollowUp(ctx context.Context, customerID, tenantID, employeeID int64, req CreateFollowUpRequest) (*FollowUpResponse, error) {
	// Validate request
	if req.Type == "" {
		return nil, fmt.Errorf("type is required")
	}
	if req.Content == "" {
		return nil, fmt.Errorf("content is required")
	}

	followUp, err := s.store.CreateCustomerFollowUp(ctx, customerID, tenantID, employeeID, req)
	if err != nil {
		return nil, err
	}

	return toFollowUpResponse(followUp), nil
}

// GetCustomerMembership retrieves customer membership information
func (s *Service) GetCustomerMembership(ctx context.Context, customerID int64) (*CustomerMembership, error) {
	return s.store.GetCustomerMembership(ctx, customerID)
}

// Tag Services

// ListCustomerTags retrieves a paginated list of customer tags
func (s *Service) ListCustomerTags(ctx context.Context, req TagListRequest) ([]*TagResponse, int, error) {
	// Set default pagination
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	if req.PageSize > 100 {
		req.PageSize = 100
	}

	tags, total, err := s.store.ListCustomerTags(ctx, req)
	if err != nil {
		return nil, 0, err
	}

	responses := make([]*TagResponse, len(tags))
	for i, ct := range tags {
		responses[i] = toTagResponse(ct)
	}

	return responses, total, nil
}

// GetCustomerTagByID retrieves a customer tag by ID
func (s *Service) GetCustomerTagByID(ctx context.Context, id int64) (*TagResponse, error) {
	tag, err := s.store.GetCustomerTagByID(ctx, id)
	if err != nil {
		return nil, err
	}

	return toTagResponse(tag), nil
}

// CreateCustomerTag creates a new customer tag
func (s *Service) CreateCustomerTag(ctx context.Context, tenantID, createdBy int64, req CreateTagRequest) (*TagResponse, error) {
	// Validate request
	if req.Name == "" {
		return nil, fmt.Errorf("name is required")
	}

	tag, err := s.store.CreateCustomerTag(ctx, tenantID, createdBy, req)
	if err != nil {
		return nil, err
	}

	return toTagResponse(tag), nil
}

// UpdateCustomerTag updates a customer tag
func (s *Service) UpdateCustomerTag(ctx context.Context, id int64, req UpdateTagRequest) (*TagResponse, error) {
	tag, err := s.store.UpdateCustomerTag(ctx, id, req)
	if err != nil {
		return nil, err
	}

	return toTagResponse(tag), nil
}

// DeleteCustomerTag deletes a customer tag
func (s *Service) DeleteCustomerTag(ctx context.Context, id int64) error {
	return s.store.DeleteCustomerTag(ctx, id)
}

// Group Services

// ListCustomerGroups retrieves a paginated list of customer groups
func (s *Service) ListCustomerGroups(ctx context.Context, req GroupListRequest) ([]*GroupResponse, int, error) {
	// Set default pagination
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	if req.PageSize > 100 {
		req.PageSize = 100
	}

	groups, total, err := s.store.ListCustomerGroups(ctx, req)
	if err != nil {
		return nil, 0, err
	}

	responses := make([]*GroupResponse, len(groups))
	for i, cg := range groups {
		responses[i] = toGroupResponse(cg)
	}

	return responses, total, nil
}

// GetCustomerGroupByID retrieves a customer group by ID
func (s *Service) GetCustomerGroupByID(ctx context.Context, id int64) (*GroupResponse, error) {
	group, err := s.store.GetCustomerGroupByID(ctx, id)
	if err != nil {
		return nil, err
	}

	return toGroupResponse(group), nil
}

// CreateCustomerGroup creates a new customer group
func (s *Service) CreateCustomerGroup(ctx context.Context, tenantID, createdBy int64, req CreateGroupRequest) (*GroupResponse, error) {
	// Validate request
	if req.Name == "" {
		return nil, fmt.Errorf("name is required")
	}
	if req.Type == "" {
		return nil, fmt.Errorf("type is required")
	}
	if req.Type != "static" && req.Type != "dynamic" {
		return nil, fmt.Errorf("type must be 'static' or 'dynamic'")
	}

	group, err := s.store.CreateCustomerGroup(ctx, tenantID, createdBy, req)
	if err != nil {
		return nil, err
	}

	return toGroupResponse(group), nil
}

// UpdateCustomerGroup updates a customer group
func (s *Service) UpdateCustomerGroup(ctx context.Context, id int64, req UpdateGroupRequest) (*GroupResponse, error) {
	group, err := s.store.UpdateCustomerGroup(ctx, id, req)
	if err != nil {
		return nil, err
	}

	return toGroupResponse(group), nil
}

// DeleteCustomerGroup deletes a customer group
func (s *Service) DeleteCustomerGroup(ctx context.Context, id int64) error {
	return s.store.DeleteCustomerGroup(ctx, id)
}

// Advanced Customer Services

func (s *Service) GetCustomerMomentumHistory(ctx context.Context, customerID int64) ([]MomentumHistory, error) {
	return s.store.GetCustomerMomentumHistory(ctx, customerID, 30)
}

func (s *Service) FindDuplicateCustomers(ctx context.Context, tenantID *int64, phone, email *string) ([]*CustomerResponse, error) {
	customers, err := s.store.FindDuplicateCustomers(ctx, tenantID, phone, email)
	if err != nil {
		return nil, err
	}
	responses := make([]*CustomerResponse, len(customers))
	for i, c := range customers {
		responses[i] = toCustomerResponse(c)
	}
	return responses, nil
}

func (s *Service) MergeCustomers(ctx context.Context, targetID int64, sourceIDs []int64, operatorID int64) (int64, error) {
	return s.store.MergeCustomers(ctx, targetID, sourceIDs, operatorID)
}

func (s *Service) ListConsultationRecords(ctx context.Context, customerID int64, page, pageSize int) ([]map[string]interface{}, int, error) {
	return s.store.ListConsultationRecords(ctx, customerID, page, pageSize)
}

func (s *Service) GetCustomer360Data(ctx context.Context, customerID int64) (map[string]interface{}, error) {
	return s.store.GetCustomer360Data(ctx, customerID)
}

func (s *Service) BatchTagCustomers(ctx context.Context, tenantID *int64, req BatchTagRequest) (int64, error) {
	return s.store.BatchTagCustomers(ctx, tenantID, req)
}

func (s *Service) GetTagStats(ctx context.Context, tenantID *int64) (map[string]interface{}, error) {
	return s.store.GetTagStats(ctx, tenantID)
}

func (s *Service) ListGroupMembers(ctx context.Context, tenantID, groupID int64, page, pageSize int) ([]*CustomerResponse, int, error) {
	members, total, err := s.store.ListGroupMembers(ctx, tenantID, groupID, page, pageSize)
	if err != nil {
		return nil, 0, err
	}
	responses := make([]*CustomerResponse, len(members))
	for i, m := range members {
		responses[i] = toCustomerResponse(m)
	}
	return responses, total, nil
}

func (s *Service) AddGroupMembers(ctx context.Context, groupID int64, customerIDs []int64) (int64, error) {
	return s.store.AddGroupMembers(ctx, groupID, customerIDs)
}

func (s *Service) RemoveGroupMembers(ctx context.Context, groupID int64, customerIDs []int64) (int64, error) {
	return s.store.RemoveGroupMembers(ctx, groupID, customerIDs)
}

func (s *Service) PreviewGroupRules(ctx context.Context, tenantID *int64, req RulePreviewRequest) (*RulePreviewResponse, error) {
	return s.store.PreviewGroupRules(ctx, tenantID, req.Rules)
}

func (s *Service) ValidateGroupRules(req RuleValidateRequest) *RuleValidateResponse {
	_, _, errs := parseRuleConditions(req.Rules)
	if len(errs) > 0 {
		return &RuleValidateResponse{
			IsValid: false,
			Errors:  errs,
		}
	}
	return &RuleValidateResponse{
		IsValid: true,
		Errors:  []string{},
	}
}

// Helper functions

// mergeRecentInteractions combines the newest contact interaction and the
// newest visit fact of a customer into a single time-ordered list so customer
// list views show external HIS visits as part of the recent lifecycle.
func mergeRecentInteractions(customerID int64, interMap map[int64]CustomerInteraction, encMap map[int64]EncounterSummary) []CustomerInteractionSummary {
	items := []CustomerInteractionSummary{}
	if ci, ok := interMap[customerID]; ok {
		items = append(items, CustomerInteractionSummary{
			ID:              ci.ID,
			InteractionType: ci.Type,
			Direction:       &ci.Direction,
			ContentSummary:  ci.Content,
			CreatedAt:       stringPtr(ci.CreatedAt.Format("2006-01-02T15:04:05Z07:00")),
			OccurredAt:      stringPtr(ci.InteractedAt.Format("2006-01-02T15:04:05Z07:00")),
		})
	}
	if e, ok := encMap[customerID]; ok {
		items = append(items, encounterInteractionSummary(e))
	}
	sortRecentInteractions(items)
	return items
}

// encounterInteractionSummary renders a visit fact as an interaction summary
// for customer list views.
func encounterInteractionSummary(e EncounterSummary) CustomerInteractionSummary {
	visitTypeCN := map[string]string{
		"first_visit":  "初诊",
		"return_visit": "复诊",
		"follow_up":    "随访",
	}[e.VisitType]
	parts := []string{}
	if e.Diagnosis != "" {
		parts = append(parts, "诊断："+e.Diagnosis)
	}
	if e.ProviderName != "" {
		parts = append(parts, "医生："+e.ProviderName)
	}
	// 就诊类型未知时不再拼成“就诊：就诊”，只写“就诊记录”，有诊断/医生再补齐。
	summary := "就诊记录"
	if visitTypeCN != "" {
		summary = "就诊：" + visitTypeCN
	}
	if len(parts) > 0 {
		summary += " · " + strings.Join(parts, " · ")
	}
	t := e.StartedAt.Format("2006-01-02T15:04:05Z07:00")
	return CustomerInteractionSummary{
		InteractionType: "visit",
		ContentSummary:  &summary,
		OccurredAt:      &t,
		CreatedAt:       &t,
	}
}

// sortRecentInteractions orders interaction summaries by occurred time,
// newest first.
func sortRecentInteractions(items []CustomerInteractionSummary) {
	sort.SliceStable(items, func(i, j int) bool {
		return interactionTime(items[i]) > interactionTime(items[j])
	})
}

func interactionTime(x CustomerInteractionSummary) string {
	if x.OccurredAt != nil {
		return *x.OccurredAt
	}
	if x.CreatedAt != nil {
		return *x.CreatedAt
	}
	return ""
}

// toCustomerResponse converts a Customer to CustomerResponse
func toCustomerResponse(c *Customer) *CustomerResponse {
	resp := &CustomerResponse{
		ID:                   c.ID,
		TenantID:             c.TenantID,
		Name:                 c.Name,
		Phone:                c.Phone,
		Email:                c.Email,
		Gender:               c.Gender,
		Age:                  c.Age,
		Source:               c.Source,
		Status:               c.Status,
		Momentum:             c.Momentum,
		AssignedTo:           c.AssignedTo,
		LifecycleStage:       c.LifecycleStage,
		ValueScore:           c.ValueScore,
		FirstChannel:         c.FirstChannel,
		IdentityCount:        c.IdentityCount,
		TotalInteractions:    c.TotalInteractions,
		DealCount:            c.DealCount,
		PendingCount:         c.PendingCount,
		TotalConvertedAmount: c.TotalConvertedAmount,
		LastConsultationItem: c.LastConsultationItem,
		LastDealResult:       c.LastDealResult,
		Notes:                c.Notes,
		ExtraData:            c.ExtraData,
		CreatedAt:            formatWallClock(c.CreatedAt),
		UpdatedAt:            c.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
	resp.FirstContactAt = stringPtr(resp.CreatedAt)

	if c.AssignedAt != nil {
		formatted := c.AssignedAt.Format("2006-01-02T15:04:05Z07:00")
		resp.AssignedAt = &formatted
	}

	if c.ConvertedAt != nil {
		formatted := formatWallClock(*c.ConvertedAt)
		resp.ConvertedAt = &formatted
	}

	if c.LastContactedAt != nil {
		formatted := formatWallClock(*c.LastContactedAt)
		resp.LastContactedAt = &formatted
	}

	if c.NextFollowUpAt != nil {
		formatted := formatWallClock(*c.NextFollowUpAt)
		resp.NextFollowUpAt = &formatted
	}
	if c.LastInteractionAt != nil {
		formatted := c.LastInteractionAt.Format("2006-01-02T15:04:05Z07:00")
		resp.LastInteractionAt = &formatted
		// last_contacted_at 不再由库表维护：对外出口统一用实时聚合值，兼容老读者。
		resp.LastContactedAt = &formatted
	}
	resp.LastActivityKind = c.LastActivityKind
	if c.LastActivityAt != nil {
		formatted := c.LastActivityAt.Format("2006-01-02T15:04:05Z07:00")
		resp.LastActivityAt = &formatted
	}

	return resp
}

// formatWallClock 用于 customers 表的 timestamp without time zone 列：
// 库里存的是墙上时间，直接按原样输出、不带时区，避免前端再按 UTC 加 8 小时。
func formatWallClock(t time.Time) string {
	return t.Format("2006-01-02T15:04:05")
}

func stringPtr(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

// toInteractionResponse converts a CustomerInteraction to InteractionResponse
func toInteractionResponse(ci *CustomerInteraction) *InteractionResponse {
	return &InteractionResponse{
		ID:           ci.ID,
		CustomerID:   ci.CustomerID,
		Type:         ci.Type,
		Direction:    ci.Direction,
		Content:      ci.Content,
		Duration:     ci.Duration,
		RecordingID:  ci.RecordingID,
		EmployeeID:   ci.EmployeeID,
		EmployeeName: "", // TODO: Join with employees table
		InteractedAt: ci.InteractedAt.Format("2006-01-02T15:04:05Z07:00"),
		CreatedAt:    ci.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

// toFollowUpResponse converts a CustomerFollowUp to FollowUpResponse
func toFollowUpResponse(cf *CustomerFollowUp) *FollowUpResponse {
	resp := &FollowUpResponse{
		ID:           cf.ID,
		CustomerID:   cf.CustomerID,
		Type:         cf.Type,
		Status:       cf.Status,
		Content:      cf.Content,
		EmployeeID:   cf.EmployeeID,
		EmployeeName: "", // TODO: Join with employees table
		CreatedAt:    cf.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:    cf.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}

	if cf.ScheduledAt != nil {
		formatted := cf.ScheduledAt.Format("2006-01-02T15:04:05Z07:00")
		resp.ScheduledAt = &formatted
	}

	if cf.CompletedAt != nil {
		formatted := cf.CompletedAt.Format("2006-01-02T15:04:05Z07:00")
		resp.CompletedAt = &formatted
	}

	return resp
}

// toTagResponse converts a CustomerTag to TagResponse
func toTagResponse(ct *CustomerTag) *TagResponse {
	return &TagResponse{
		ID:            ct.ID,
		TenantID:      ct.TenantID,
		Name:          ct.Name,
		Color:         ct.Color,
		Description:   ct.Description,
		CustomerCount: 0, // TODO: Count from customer_tag_assignments
		CreatedAt:     ct.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:     ct.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

// toGroupResponse converts a CustomerGroup to GroupResponse
func toGroupResponse(cg *CustomerGroup) *GroupResponse {
	return &GroupResponse{
		ID:          cg.ID,
		TenantID:    cg.TenantID,
		Name:        cg.Name,
		Description: cg.Description,
		Type:        cg.Type,
		Rules:       cg.Rules,
		MemberCount: cg.MemberCount,
		CreatedAt:   cg.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:   cg.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

// Populate lists and details through the same batched contact projection.
func (s *Service) populateContactIdentities(ctx context.Context, responses []*CustomerResponse) error {
	// P2-8：联系方式必须按客户所属租户加载，禁止 tenantID=0（=不过滤）的 fail-open。
	tenantID := int64(0)
	for _, r := range responses {
		if r == nil || r.TenantID <= 0 {
			continue
		}
		if tenantID == 0 {
			tenantID = r.TenantID
		} else if tenantID != r.TenantID {
			return fmt.Errorf("customer contacts across tenants are not allowed")
		}
	}
	if tenantID <= 0 {
		return fmt.Errorf("customer tenant is required")
	}
	ids := make([]int64, 0, len(responses))
	for _, r := range responses {
		ids = append(ids, r.ID)
	}
	contacts, err := customercontact.Load(ctx, s.store.pool, tenantID, ids)
	if err != nil {
		return fmt.Errorf("load customer contacts: %w", err)
	}
	for _, r := range responses {
		for _, c := range contacts[r.ID] {
			item := CustomerIdentityResponse{ID: c.ID, ChannelType: c.ChannelType, Status: "active"}
			if c.ExternalID != "" {
				value := c.ExternalID
				item.ExternalID = &value
			}
			if c.ExternalName != "" {
				value := c.ExternalName
				item.ExternalName = &value
			}
			r.Identities = append(r.Identities, item)
		}
	}
	return nil
}
