-- 存量客户经营阶段初始化（事实驱动，只升级不降级）
-- 事实：his_orders.paid_total>0 → 已购买；encounters → 已到院。
-- 执行前先统计，执行后再统计对比。

-- 1) 已购买（有实付订单）→ converted / patient
UPDATE customers c SET
  status='converted', lifecycle_stage='patient', updated_at=NOW()
WHERE c.deleted_at IS NULL
  AND c.status NOT IN ('refunded','lost')
  AND EXISTS (
    SELECT 1 FROM his_orders o
    WHERE o.tenant_id=c.tenant_id AND o.customer_id=c.id AND COALESCE(o.paid_total,0) > 0
  );

-- 2) 已到院（有就诊，但无实付订单）→ contacted / visited
UPDATE customers c SET
  status='contacted', lifecycle_stage='visited', updated_at=NOW()
WHERE c.deleted_at IS NULL
  AND c.status='lead' AND COALESCE(c.lifecycle_stage,'unknown')='unknown'
  AND EXISTS (
    SELECT 1 FROM encounters e
    WHERE e.tenant_id=c.tenant_id AND e.patient_id=c.id
  )
  AND NOT EXISTS (
    SELECT 1 FROM his_orders o
    WHERE o.tenant_id=c.tenant_id AND o.customer_id=c.id AND COALESCE(o.paid_total,0) > 0
  );
