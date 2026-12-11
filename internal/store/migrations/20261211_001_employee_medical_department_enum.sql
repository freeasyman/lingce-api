-- 员工临床专科枚举补全：医美科、体检中心
-- 背景：organization_department_dict 已包含 medical_beauty / physical_exam，
-- 但 employees.medical_department_code 的 CHECK 约束和 API/前端枚举遗漏了这两个值。
-- 本迁移只放宽 CHECK，不修改任何现有员工数据。

ALTER TABLE employees
    DROP CONSTRAINT IF EXISTS employees_medical_department_code_check;

ALTER TABLE employees
    ADD CONSTRAINT employees_medical_department_code_check
    CHECK (
        medical_department_code IS NULL
        OR medical_department_code IN (
            'general_outpatient',
            'internal_medicine',
            'surgery',
            'orthopedics',
            'gynecology',
            'obstetrics',
            'pediatrics',
            'tcm',
            'dental',
            'dermatology',
            'medical_beauty',
            'ophthalmology',
            'otolaryngology',
            'physical_exam',
            'rehabilitation',
            'emergency'
        )
    );
