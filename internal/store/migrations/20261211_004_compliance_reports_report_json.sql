-- 合规卫士历史报告：补充生成内容的 JSON 快照（title/doc_no/period_line/sections），
-- 让报告页预览与导出的 Word 渲染同一份生成结果。
-- 幂等：重复执行不报错；旧记录 report_json 为空，读取接口按空 sections 返回。
-- 署名：DSH
-- 时间：2026-12-11

ALTER TABLE compliance_reports ADD COLUMN IF NOT EXISTS report_json JSONB;
