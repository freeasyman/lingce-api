-- 随访信号字典调整：妇产拆分（妇科 / 产科），新增内科 / 外科（v1，来源《随访枚举字典 v1》）。
-- 删除旧的 obg_* 妇产合并码，换成妇科 / 产科独立码；总数 142 → 174。

DELETE FROM followup_dictionaries WHERE tenant_id = 0 AND kind = 'risk_signal' AND code LIKE 'obg\_%';

INSERT INTO followup_dictionaries (tenant_id, kind, intent_code, code, label, level, specialty, sort)
VALUES
(0, 'risk_signal', '', 'med_dyspnea_worse', '呼吸困难明显加重', 'red', '内科', 10),
(0, 'risk_signal', '', 'med_hemoptysis', '咯血', 'red', '内科', 20),
(0, 'risk_signal', '', 'med_fever_persist', '高热不退', 'red', '内科', 30),
(0, 'risk_signal', '', 'med_hematochezia', '便血 / 黑便', 'red', '内科', 40),
(0, 'risk_signal', '', 'med_jaundice', '皮肤巩膜黄染', 'red', '内科', 50),
(0, 'risk_signal', '', 'med_abdominal_pain_severe', '剧烈腹痛', 'red', '内科', 60),
(0, 'risk_signal', '', 'med_edema_worse', '明显水肿 / 尿少', 'red', '内科', 70),
(0, 'risk_signal', '', 'med_cough_worse', '咳嗽咳痰明显加重', 'yellow', '内科', 80),
(0, 'risk_signal', '', 'med_appetite_loss', '食欲明显下降', 'yellow', '内科', 90),
(0, 'risk_signal', '', 'med_fever_mild', '发热未退', 'yellow', '内科', 100),
(0, 'risk_signal', '', 'med_meds_runout', '药物用完未续', 'yellow', '内科', 110),
(0, 'risk_signal', '', 'med_lab_checkup_unclear', '复查 / 化验时间记不清', 'none', '内科', 120),
(0, 'risk_signal', '', 'surg_wound_dehiscence', '术后伤口裂开', 'red', '外科', 10),
(0, 'risk_signal', '', 'surg_drain_bleeding', '引流液突然增多 / 带血', 'red', '外科', 20),
(0, 'risk_signal', '', 'surg_abdominal_distension_pain', '腹胀腹痛进行性加重', 'red', '外科', 30),
(0, 'risk_signal', '', 'surg_wound_infection', '伤口红肿热痛伴发热', 'red', '外科', 40),
(0, 'risk_signal', '', 'surg_leg_swelling', '下肢肿胀疼痛（疑血栓）', 'red', '外科', 50),
(0, 'risk_signal', '', 'surg_drain_fell_off', '引流管脱落', 'red', '外科', 60),
(0, 'risk_signal', '', 'surg_stoma_ischemia', '造口发黑 / 血运差', 'red', '外科', 70),
(0, 'risk_signal', '', 'surg_no_flatus', '术后未排气排便、腹胀', 'yellow', '外科', 80),
(0, 'risk_signal', '', 'surg_dressing_unclear', '换药时间记不清', 'yellow', '外科', 90),
(0, 'risk_signal', '', 'surg_diet_unclear', '术后饮食记不清', 'yellow', '外科', 100),
(0, 'risk_signal', '', 'surg_mild_wound_pain', '切口轻微疼痛', 'none', '外科', 110),
(0, 'risk_signal', '', 'gyn_hemorrhage', '异常阴道大量出血', 'red', '妇科', 10),
(0, 'risk_signal', '', 'gyn_abdominal_pain_severe', '下腹剧痛', 'red', '妇科', 20),
(0, 'risk_signal', '', 'gyn_wound_infection', '术后伤口红肿热痛', 'red', '妇科', 30),
(0, 'risk_signal', '', 'gyn_pelvic_infection', '白带异常伴发热腹痛', 'red', '妇科', 40),
(0, 'risk_signal', '', 'gyn_post_abortion_bleeding', '流产 / 引产术后大出血', 'red', '妇科', 50),
(0, 'risk_signal', '', 'gyn_bleeding_irregular', '月经紊乱、出血明显增多', 'yellow', '妇科', 60),
(0, 'risk_signal', '', 'gyn_discharge_abnormal', '白带异常', 'yellow', '妇科', 70),
(0, 'risk_signal', '', 'gyn_incision_oozing', '切口渗液', 'yellow', '妇科', 80),
(0, 'risk_signal', '', 'gyn_checkup_unclear', '复查时间记不清', 'none', '妇科', 90),
(0, 'risk_signal', '', 'obs_fetal_movement_stop', '胎动明显减少 / 消失', 'red', '产科', 10),
(0, 'risk_signal', '', 'obs_water_broken', '破水', 'red', '产科', 20),
(0, 'risk_signal', '', 'obs_preterm_labor_signs', '未足月规律宫缩 / 下腹坠痛', 'red', '产科', 30),
(0, 'risk_signal', '', 'obs_preeclampsia_signs', '头痛、视物模糊（疑子痫前期）', 'red', '产科', 40),
(0, 'risk_signal', '', 'obs_hemorrhage', '阴道大量出血', 'red', '产科', 50),
(0, 'risk_signal', '', 'obs_postpartum_fever', '产后发热', 'red', '产科', 60),
(0, 'risk_signal', '', 'obs_lochia_smell', '恶露有异味', 'yellow', '产科', 70),
(0, 'risk_signal', '', 'obs_postpartum_blues', '情绪明显低落（疑产后抑郁）', 'yellow', '产科', 80),
(0, 'risk_signal', '', 'obs_breastfeeding_trouble', '哺乳困难 / 涨奶疼痛', 'yellow', '产科', 90),
(0, 'risk_signal', '', 'obs_incision_oozing', '剖宫产切口隐痛渗液', 'yellow', '产科', 100),
(0, 'risk_signal', '', 'obs_checkup_unclear', '产检 / 复查时间记不清', 'none', '产科', 110)
ON CONFLICT (tenant_id, kind, intent_code, code) DO UPDATE
SET label = EXCLUDED.label, level = EXCLUDED.level, specialty = EXCLUDED.specialty, sort = EXCLUDED.sort;
