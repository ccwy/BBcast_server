package store

import "database/sql"

const trackCols = `id,tenant_id,device_id,name,start_name,end_name,status,distance_m,point_count,start_lat,start_lng,end_lat,end_lng,started_at,ended_at,created_at`

func scanTrack(sc interface{ Scan(...any) error }) (LocationTrack, error) {
	var t LocationTrack
	var name, startName, endName, status sql.NullString
	var started, ended, created int64
	err := sc.Scan(
		&t.ID, &t.TenantID, &t.DeviceID, &name, &startName, &endName, &status,
		&t.DistanceM, &t.PointCount, &t.StartLat, &t.StartLng, &t.EndLat, &t.EndLng,
		&started, &ended, &created,
	)
	if err != nil {
		return LocationTrack{}, err
	}
	t.Name = name.String
	t.StartName = startName.String
	t.EndName = endName.String
	t.Status = status.String
	t.StartedAt = msToTime(started)
	t.EndedAt = msToTime(ended)
	t.CreatedAt = msToTime(created)
	return t, nil
}

func (s *Store) CreateLocationTrack(t LocationTrack) error {
	_, err := s.db.Exec(
		`INSERT INTO location_tracks(`+trackCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.TenantID, t.DeviceID, t.Name, t.StartName, t.EndName, t.Status,
		t.DistanceM, t.PointCount, t.StartLat, t.StartLng, t.EndLat, t.EndLng,
		timeToMs(t.StartedAt), timeToMs(t.EndedAt), timeToMs(t.CreatedAt),
	)
	return err
}

func (s *Store) UpdateLocationTrack(t LocationTrack) error {
	_, err := s.db.Exec(
		`UPDATE location_tracks SET tenant_id=?,device_id=?,name=?,start_name=?,end_name=?,status=?,distance_m=?,point_count=?,start_lat=?,start_lng=?,end_lat=?,end_lng=?,started_at=?,ended_at=?,created_at=? WHERE id=?`,
		t.TenantID, t.DeviceID, t.Name, t.StartName, t.EndName, t.Status,
		t.DistanceM, t.PointCount, t.StartLat, t.StartLng, t.EndLat, t.EndLng,
		timeToMs(t.StartedAt), timeToMs(t.EndedAt), timeToMs(t.CreatedAt), t.ID,
	)
	return err
}

func (s *Store) DeleteLocationTrack(id string) error {
	if _, err := s.db.Exec(`DELETE FROM location_track_points WHERE track_id=?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM location_tracks WHERE id=?`, id)
	return err
}

func (s *Store) LocationTrackByID(id string) (LocationTrack, bool) {
	row := s.db.QueryRow(`SELECT `+trackCols+` FROM location_tracks WHERE id=?`, id)
	t, err := scanTrack(row)
	if err != nil {
		return LocationTrack{}, false
	}
	return t, true
}

// LocationTracksByDevice 返回设备最近的轨迹，默认 50 条。
func (s *Store) LocationTracksByDevice(deviceID string, limit int) []LocationTrack {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(
		`SELECT `+trackCols+` FROM location_tracks WHERE device_id=? ORDER BY created_at DESC, id DESC LIMIT ?`,
		deviceID, limit,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]LocationTrack, 0)
	for rows.Next() {
		if t, err := scanTrack(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// ActiveLocationTrackByDevice 找设备正在记录的轨迹（服务重启后用于恢复采样）。
func (s *Store) ActiveLocationTrackByDevice(deviceID string) (LocationTrack, bool) {
	row := s.db.QueryRow(
		`SELECT `+trackCols+` FROM location_tracks WHERE device_id=? AND status=? ORDER BY started_at DESC LIMIT 1`,
		deviceID, TrackRecording,
	)
	t, err := scanTrack(row)
	if err != nil {
		return LocationTrack{}, false
	}
	return t, true
}

func (s *Store) ActiveLocationTracks() []LocationTrack {
	rows, err := s.db.Query(`SELECT `+trackCols+` FROM location_tracks WHERE status=? ORDER BY started_at`, TrackRecording)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]LocationTrack, 0)
	for rows.Next() {
		if t, err := scanTrack(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func (s *Store) AddLocationTrackPoint(p LocationTrackPoint) (int64, error) {
	res, err := s.db.Exec(
		`INSERT INTO location_track_points(track_id,lat,lng,accuracy,provider,recorded_at) VALUES(?,?,?,?,?,?)`,
		p.TrackID, p.Lat, p.Lng, p.Accuracy, p.Provider, timeToMs(p.RecordedAt),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// LocationTrackPoints 按时间顺序返回轨迹点。上限防止异常长轨迹一次拖垮浏览器。
func (s *Store) LocationTrackPoints(trackID string, limit int) []LocationTrackPoint {
	if limit <= 0 || limit > 50000 {
		limit = 20000
	}
	rows, err := s.db.Query(
		`SELECT id,track_id,lat,lng,accuracy,provider,recorded_at FROM location_track_points WHERE track_id=? ORDER BY recorded_at, id LIMIT ?`,
		trackID, limit,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]LocationTrackPoint, 0)
	for rows.Next() {
		var p LocationTrackPoint
		var recorded int64
		var provider sql.NullString
		if err := rows.Scan(&p.ID, &p.TrackID, &p.Lat, &p.Lng, &p.Accuracy, &provider, &recorded); err == nil {
			p.Provider = provider.String
			p.RecordedAt = msToTime(recorded)
			out = append(out, p)
		}
	}
	return out
}

// CountLocationTrackPoints 用于轨迹列表显示点数，不加载坐标。
func (s *Store) CountLocationTrackPoints(trackID string) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM location_track_points WHERE track_id=?`, trackID).Scan(&n)
	return n
}
