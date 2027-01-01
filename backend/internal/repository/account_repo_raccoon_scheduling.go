package repository

import (
	"context"
	"encoding/json"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// GetRaccoonSchedulingAccount reads the credential, proxy and memberships from
// one PostgreSQL snapshot. Scheduling checks binding IDs and priorities only,
// so leave Groups and AccountGroups[i].Group unloaded.
func (r *accountRepository) GetRaccoonSchedulingAccount(ctx context.Context, id int64) (*service.Account, error) {
	const query = `
		SELECT json_build_object(
			'account', a,
			'proxy', p,
			'origin', origin.name,
			'bindings', (SELECT json_agg(ag ORDER BY ag.priority, ag.group_id)
			             FROM account_groups ag WHERE ag.account_id = a.id)
		)
		FROM accounts a
		LEFT JOIN proxies p ON p.id = a.proxy_id AND p.deleted_at IS NULL
		LEFT JOIN proxies origin ON origin.id = a.proxy_fallback_origin_id AND origin.deleted_at IS NULL
		WHERE a.id = $1 AND a.platform = $2 AND a.deleted_at IS NULL`
	var raw []byte
	if err := scanSingleRow(ctx, r.accountTransactionScope(ctx).sql, query, []any{id, service.PlatformRaccoon}, &raw); err != nil {
		return nil, translatePersistenceError(err, service.ErrAccountNotFound, nil)
	}
	var row struct {
		Account  dbent.Account        `json:"account"`
		Proxy    *dbent.Proxy         `json:"proxy"`
		Origin   *string              `json:"origin"`
		Bindings []dbent.AccountGroup `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	account := accountEntityToService(&row.Account)
	account.Proxy = proxyEntityToService(row.Proxy)
	account.ProxyFallbackOriginName = row.Origin
	for _, ag := range row.Bindings {
		account.GroupIDs = append(account.GroupIDs, ag.GroupID)
		account.AccountGroups = append(account.AccountGroups, service.AccountGroup{
			AccountID: ag.AccountID,
			GroupID:   ag.GroupID,
			Priority:  ag.Priority,
			CreatedAt: ag.CreatedAt,
		})
	}
	return account, nil
}
