-- coverage_hours is how many hours of the day the stored cost covers, from the first time the workload ran
-- that day to the end of the day (or to when it was recorded, for today). It is under 24 for the day an
-- application was created, so the month's run rate does not count that partial day as a whole one. NULL
-- for a day recorded before this column: it reads as a whole day.
ALTER TABLE cost_daily ADD COLUMN IF NOT EXISTS coverage_hours DOUBLE PRECISION;
