package job

// Repository 是任务与结果的存储端口。内存实现位于
// infrastructure/persistence/job_repository.go——"不落盘"是有意设计：
// 状态随 daemon 进程消亡，与容器状态随 dockerd 消亡同理。
//
// 任务的生命周期状态由 Job 实体自身管理（Start/Complete/Fail），本端口
// 只负责存取：队列出入与完成态任务的"只消费一次"交付。
// 注意：等待者唤醒（waiter channel）与流式增量管道属于并发协调职责，
// 由 application 层持有，不在本端口内。
type Repository interface {
	// Enqueue 将排队中的任务追加到队尾（提交顺序）。
	Enqueue(Job)
	// Pop 取出队头任务交给 worker；队列为空时 ok=false。
	Pop() (Job, bool)
	// SaveFinished 存储已到终态（done/failed）的任务，供交付语义取用。
	SaveFinished(Job)
	// TakeFinished 取出最新一份到终态的任务并移除——结果只消费一次。
	TakeFinished() (Job, bool)
	// FinishedByID 按 id 查找到终态的任务（不移除）。
	FinishedByID(id string) (Job, bool)
	// RemoveFinished 移除指定任务（Wait 交付后调用，避免二次交付）。
	RemoveFinished(id string)
	// Stats 快照队列状态：排队中的任务 id（提交顺序）与已到终态的任务数。
	Stats() (queueIDs []string, finished int)
}
