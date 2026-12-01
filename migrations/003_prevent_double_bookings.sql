-- Prevent simultaneous or duplicate active bookings for the same date and time slot.
-- Rejected and cancelled bookings release the slot for other customers.
CREATE UNIQUE INDEX IF NOT EXISTS uniq_bookings_active_slot
ON bookings (preferred_date, preferred_time)
WHERE status NOT IN ('rejected', 'cancelled');
