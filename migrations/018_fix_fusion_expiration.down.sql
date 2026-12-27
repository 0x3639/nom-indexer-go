-- migrations/018_fix_fusion_expiration.down.sql
UPDATE fusions SET expiration_height = momentum_height + 360
WHERE expiration_height = momentum_height + 3599;
