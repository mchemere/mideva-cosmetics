package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mchemere/gifted-hands/backend/internal/models"
)

var ErrSlotTaken = errors.New("appointment slot already booked")

type BookingRepository struct{ DB *sql.DB }

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (r *BookingRepository) Create(ctx context.Context, b *models.Booking) error {
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists bool
	err = tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM bookings
			WHERE preferred_date = $1
			  AND preferred_time = $2
			  AND status NOT IN ('rejected', 'cancelled')
		)`, b.PreferredDate, b.PreferredTime).Scan(&exists)
	if err != nil {
		return err
	}
	if exists {
		return ErrSlotTaken
	}

	err = tx.QueryRowContext(ctx, `INSERT INTO bookings (customer_name,phone_number,email,service_id,service_name,preferred_date,preferred_time,message,status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'pending') RETURNING id,status,created_at,updated_at`,
		b.CustomerName, b.PhoneNumber, b.Email, b.ServiceID, b.ServiceName, b.PreferredDate, b.PreferredTime, b.Message).Scan(&b.ID, &b.Status, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrSlotTaken
		}
		return err
	}
	return tx.Commit()
}

func (r *BookingRepository) BookedTimesByDate(ctx context.Context, date string) ([]string, error) {
	rows, err := r.DB.QueryContext(ctx, `
		SELECT preferred_time
		FROM bookings
		WHERE preferred_date = $1
		  AND status NOT IN ('rejected', 'cancelled')
		ORDER BY preferred_time ASC`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	times := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		times = append(times, t)
	}
	return times, rows.Err()
}

func (r *BookingRepository) List(ctx context.Context) ([]models.Booking, error) {
	rows, err := r.DB.QueryContext(ctx, `SELECT id,customer_name,phone_number,email,service_id,service_name,to_char(preferred_date,'YYYY-MM-DD'),preferred_time,message,status,admin_notes,created_at,updated_at FROM bookings ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Booking
	for rows.Next() {
		var b models.Booking
		if err := rows.Scan(&b.ID, &b.CustomerName, &b.PhoneNumber, &b.Email, &b.ServiceID, &b.ServiceName, &b.PreferredDate, &b.PreferredTime, &b.Message, &b.Status, &b.AdminNotes, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (r *BookingRepository) GetByID(ctx context.Context, id int) (*models.Booking, error) {
	var b models.Booking
	err := r.DB.QueryRowContext(ctx, `SELECT id,customer_name,phone_number,email,service_id,service_name,to_char(preferred_date,'YYYY-MM-DD'),preferred_time,message,status,admin_notes,created_at,updated_at FROM bookings WHERE id=$1`, id).
		Scan(&b.ID, &b.CustomerName, &b.PhoneNumber, &b.Email, &b.ServiceID, &b.ServiceName, &b.PreferredDate, &b.PreferredTime, &b.Message, &b.Status, &b.AdminNotes, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (r *BookingRepository) UpdateStatus(ctx context.Context, id int, status string, notes *string) error {
	res, err := r.DB.ExecContext(ctx, `UPDATE bookings SET status=$1, admin_notes=$2 WHERE id=$3`, status, notes, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrSlotTaken
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *BookingRepository) Delete(ctx context.Context, id int) error {
	res, err := r.DB.ExecContext(ctx, `DELETE FROM bookings WHERE id=$1`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
