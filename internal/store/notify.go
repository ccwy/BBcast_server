package store

// NotifyRecord 服务端发送的通知记录（已投递与离线待发同表落库，重启不失效）。
type NotifyRecord struct {
	ID       string
	TenantID string
	DeviceID string
	Title    string
	Body     string
	Popup    bool
	Bar      bool
	Time     int64 // UnixMilli
	Closed   bool
	Pending  bool
}

const notifyCols = `id,tenant_id,device_id,title,body,popup,bar,created_at,closed,pending`

func scanNotify(row interface{ Scan(...any) error }) (NotifyRecord, error) {
	var r NotifyRecord
	var popup, bar, closed, pending int
	err := row.Scan(&r.ID, &r.TenantID, &r.DeviceID, &r.Title, &r.Body, &popup, &bar, &r.Time, &closed, &pending)
	r.Popup, r.Bar, r.Closed, r.Pending = i2b(popup), i2b(bar), i2b(closed), i2b(pending)
	return r, err
}

// CreateNotify 插入一条通知记录。pending 时先查单设备待发上限（达限返回 false 不插入）；
// 插入后裁剪同租户已投递记录至 maxSent（待发不裁，裁掉即永远投递不了）。
// 上限检查与插入同事务，SQLite 单连接串行化，并发发送不会超限。
func (s *Store) CreateNotify(r NotifyRecord, maxSent, maxPendingPerDevice int) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if r.Pending {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sent_notifications WHERE device_id=? AND pending=1`, r.DeviceID).Scan(&n); err != nil {
			return false, err
		}
		if n >= maxPendingPerDevice {
			return false, nil
		}
	}
	if _, err := tx.Exec(`INSERT INTO sent_notifications(`+notifyCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.TenantID, r.DeviceID, r.Title, r.Body, b2i(r.Popup), b2i(r.Bar), r.Time, b2i(r.Closed), b2i(r.Pending)); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM sent_notifications WHERE tenant_id=? AND pending=0 AND seq NOT IN
		(SELECT seq FROM sent_notifications WHERE tenant_id=? AND pending=0 ORDER BY seq DESC LIMIT ?)`,
		r.TenantID, r.TenantID, maxSent); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// NotifyList 某租户通知记录，最新在前（seq 倒序，同毫秒发送顺序不乱）。
func (s *Store) NotifyList(tenantID string) ([]NotifyRecord, error) {
	rows, err := s.db.Query(`SELECT `+notifyCols+` FROM sent_notifications WHERE tenant_id=? ORDER BY seq DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NotifyRecord{}
	for rows.Next() {
		r, err := scanNotify(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OldestPendingNotify 设备最早一条待发（按发送顺序投递）。
func (s *Store) OldestPendingNotify(deviceID string) (NotifyRecord, bool) {
	r, err := scanNotify(s.db.QueryRow(`SELECT `+notifyCols+` FROM sent_notifications
		WHERE device_id=? AND pending=1 ORDER BY seq ASC LIMIT 1`, deviceID))
	return r, err == nil
}

// MarkNotifyDelivered 待发投递成功清 pending。
func (s *Store) MarkNotifyDelivered(id string) error {
	_, err := s.db.Exec(`UPDATE sent_notifications SET pending=0 WHERE id=?`, id)
	return err
}

// CancelPendingNotify 取消尚未投递的待发（标记已关闭，上线不再推送）；
// 记录不存在/已投递/不属于该租户返回 false。
func (s *Store) CancelPendingNotify(tenantID, id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE sent_notifications SET pending=0, closed=1 WHERE id=? AND tenant_id=? AND pending=1`, id, tenantID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// NotifyDeviceID 查记录所属设备（关闭/重发按记录定位，限本租户）。
func (s *Store) NotifyDeviceID(tenantID, id string) (string, bool) {
	var deviceID string
	err := s.db.QueryRow(`SELECT device_id FROM sent_notifications WHERE id=? AND tenant_id=?`, id, tenantID).Scan(&deviceID)
	return deviceID, err == nil
}

// MarkNotifyClosed 标记记录已关闭（远程关闭成功/客户端弹窗被用户关闭）。
func (s *Store) MarkNotifyClosed(id string) error {
	_, err := s.db.Exec(`UPDATE sent_notifications SET closed=1 WHERE id=?`, id)
	return err
}

// MarkNotifyClosedByDevice 客户端回报关闭：只标记该设备自己的记录。
func (s *Store) MarkNotifyClosedByDevice(deviceID, id string) error {
	_, err := s.db.Exec(`UPDATE sent_notifications SET closed=1 WHERE id=? AND device_id=?`, id, deviceID)
	return err
}

// DeleteNotifyByIDs 删除记录（单条/批量，限本租户）；删待发等于取消投递。
func (s *Store) DeleteNotifyByIDs(tenantID string, ids []string) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	removed := 0
	for _, id := range ids {
		res, err := tx.Exec(`DELETE FROM sent_notifications WHERE id=? AND tenant_id=?`, id, tenantID)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		removed += int(n)
	}
	return removed, tx.Commit()
}

// DropPendingNotify 丢弃设备待发（设备已吊销但记录未随删除清理时兜底），返回条数。
func (s *Store) DropPendingNotify(deviceID string) int {
	res, err := s.db.Exec(`DELETE FROM sent_notifications WHERE device_id=? AND pending=1`, deviceID)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}
