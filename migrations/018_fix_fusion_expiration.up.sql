-- migrations/018_fix_fusion_expiration.up.sql
-- expiration_height was written as momentum_height + 360. The protocol locks a
-- fusion for 3600 momentums, counted from the momentum the contract block
-- acknowledges: the one before the momentum that includes it.
UPDATE fusions SET expiration_height = momentum_height + 3599
WHERE expiration_height = momentum_height + 360;
