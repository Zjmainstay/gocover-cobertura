package main

import (
	"encoding/xml"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const coberturaDTDDecl = "<!DOCTYPE coverage SYSTEM \"http://cobertura.sourceforge.net/xml/coverage-04.dtd\">\n"

func main() {
	// 调试开关
	enableDebug := os.Getenv("GOCOVER_DEBUG") != ""

	// 默认使用2倍CPU核心数作为worker数
	defaultNumWorkers := runtime.NumCPU() * 2

	// 解析命令行参数
	numWorkersFlag := flag.Int("n", defaultNumWorkers, "number of workers")
	flag.Parse()

	numWorkers := *numWorkersFlag
	if numWorkers <= 0 {
		numWorkers = defaultNumWorkers
	}

	if enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: numWorkers: %d\n", time.Now().Format("15:04:05.000"), numWorkers)
	}

	convert(os.Stdin, os.Stdout, numWorkers, enableDebug)
}

func convert(in io.Reader, out io.Writer, numWorkers int, enableDebug bool) {
	profiles, err := ParseProfiles(in)
	if err != nil {
		panic("Can't parse profiles")
	}

	srcDirs := build.Default.SrcDirs()
	sources := make([]*Source, len(srcDirs))
	for i, dir := range srcDirs {
		sources[i] = &Source{dir}
	}

	coverage := Coverage{Sources: sources, Packages: nil, Timestamp: time.Now().UnixNano() / int64(time.Millisecond)}
	err = coverage.parseProfiles(profiles, numWorkers, enableDebug)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: Failed to parse coverage profiles: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(out, xml.Header)
	fmt.Fprintf(out, coberturaDTDDecl)

	encoder := xml.NewEncoder(out)
	encoder.Indent("", "\t")
	err = encoder.Encode(coverage)
	if err != nil {
		panic(err)
	}

	fmt.Fprintln(out)
}

// preloadDirectories 预先导入所有涉及的目录，返回目录到路径的映射
func preloadDirectories(profiles []*Profile, enableDebug bool, numWorkers int) map[string]string {
	dirMap := make(map[string]bool)
	dirCache := make(map[string]string)

	// 收集所有不同的目录
	for _, profile := range profiles {
		dir, _ := filepath.Split(profile.FileName)
		dir = strings.TrimRight(dir, string(os.PathSeparator))
		if dir != "" {
			dirMap[dir] = true
		}
	}

	if enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Preloading %d directories...\n", time.Now().Format("15:04:05.000"), len(dirMap))
	}

	startTime := time.Now()

	// 并发批量导入所有目录
	dirs := make([]string, 0, len(dirMap))
	for dir := range dirMap {
		dirs = append(dirs, dir)
	}

	type importResult struct {
		dir     string
		path    string
		success bool
		err     error
	}

	// 使用worker pool并发处理目录导入
	if numWorkers > len(dirs) {
		numWorkers = len(dirs)
	}

	dirChan := make(chan string, len(dirs))
	resultChan := make(chan importResult, len(dirs))
	var wg sync.WaitGroup

	// 启动workers
	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dir := range dirChan {
				// 先尝试直接Stat
				if _, err := os.Stat(dir); err == nil {
					resultChan <- importResult{dir: dir, path: dir, success: true}
					continue
				}

				// 使用build.Import查找
				pkg, err := build.Import(dir, ".", build.FindOnly)
				if err == nil {
					resultChan <- importResult{dir: dir, path: pkg.Dir, success: true}
				} else {
					resultChan <- importResult{dir: dir, err: err, success: false}
				}
			}
		}()
	}

	// 发送任务
	for _, dir := range dirs {
		dirChan <- dir
	}
	close(dirChan)

	// 等待完成
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	// 收集结果
	importErrors := 0
	for result := range resultChan {
		if result.success {
			dirCache[result.dir] = result.path
		} else {
			importErrors++
			if enableDebug {
				fmt.Fprintf(os.Stderr, "[DEBUG] %s: Failed to import directory '%s': %v\n", time.Now().Format("15:04:05.000"), result.dir, result.err)
			}
		}
	}

	if enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Preloaded %d directories in %v\n", time.Now().Format("15:04:05.000"), len(dirCache), time.Since(startTime))
	}

	// 如果有目录导入失败，给出提示
	if importErrors > 0 && !enableDebug {
		fmt.Fprintf(os.Stderr, "Warning: Failed to import %d/%d directories. ", importErrors, len(dirMap))
		fmt.Fprintf(os.Stderr, "Set GOCOVER_DEBUG=1 for detailed information.\n")
	} else if importErrors > 0 && enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Failed to import %d/%d directories. Common causes:\n", time.Now().Format("15:04:05.000"), importErrors, len(dirMap))
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: - go.mod file syntax errors or corrupted module cache\n", time.Now().Format("15:04:05.000"))
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: - GOPATH not set correctly for non-module projects\n", time.Now().Format("15:04:05.000"))
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: - Missing source files or incorrect import paths\n", time.Now().Format("15:04:05.000"))
	}

	return dirCache
}

// mergeClasses 合并两个class切片，对于相同filename和name的class进行智能合并
func mergeClasses(existing, new []*Class) []*Class {
	// 使用map来快速查找和合并
	classMap := make(map[string]*Class)

	// 先将existing的classes放入map，key为 filename:classname
	for _, class := range existing {
		key := class.Filename + ":" + class.Name
		classMap[key] = class
	}

	// 合并new的classes
	for _, newClass := range new {
		key := newClass.Filename + ":" + newClass.Name
		if existingClass, exists := classMap[key]; exists {
			// 合并methods和lines
			existingClass.Methods = append(existingClass.Methods, newClass.Methods...)
			existingClass.Lines = append(existingClass.Lines, newClass.Lines...)
		} else {
			classMap[key] = newClass
		}
	}

	// 转回slice
	result := make([]*Class, 0, len(classMap))
	for _, class := range classMap {
		result = append(result, class)
	}

	return result
}

func (cov *Coverage) parseProfiles(profiles []*Profile, numWorkers int, enableDebug bool) error {
	cov.Packages = []*Package{}

	startTime := time.Now()

	if enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Starting parseProfiles with %d profiles\n", time.Now().Format("15:04:05.000"), len(profiles))
	}

	// 预先导入所有涉及的目录，避免重复的build.Import调用
	dirCache := preloadDirectories(profiles, enableDebug, numWorkers)

	if enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: After preloadDirectories, %d directories\n", time.Now().Format("15:04:05.000"), len(dirCache))
	}

	// 用于并发处理的结构
	type parseResult struct {
		pkgPath  string
		pkg      *Package
		err      error
		profile  *Profile
		duration time.Duration
	}

	if enableDebug {
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Using %d workers (CPU cores: %d)\n", time.Now().Format("15:04:05.000"), numWorkers, runtime.NumCPU())
	}

	profileChan := make(chan *Profile, len(profiles))
	resultChan := make(chan parseResult, len(profiles))
	var wg sync.WaitGroup

	// 启动worker pool
	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for p := range profileChan {
				profileStart := time.Now()
				pkg, err := cov.parseProfileConcurrent(p, dirCache, enableDebug)
				duration := time.Since(profileStart)

				if err != nil {
					resultChan <- parseResult{err: err, profile: p, duration: duration}
				} else {
					resultChan <- parseResult{pkgPath: pkg.Name, pkg: pkg, err: nil, profile: p, duration: duration}
				}

				if enableDebug {
					fmt.Fprintf(os.Stderr, "[DEBUG] %s: Worker %d processed %s in %v\n", time.Now().Format("15:04:05.000"), workerID, p.FileName, duration)
				}
			}
		}(i)
	}

	// 发送任务到worker pool
	go func() {
		for _, profile := range profiles {
			profileChan <- profile
		}
		close(profileChan)
	}()

	// 等待所有worker完成
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	// 收集结果并合并package
	pkgMap := make(map[string]*Package)
	successCount := 0
	var failedProfiles []parseResult

	for result := range resultChan {
		if result.err != nil {
			failedProfiles = append(failedProfiles, result)
			if enableDebug {
				fmt.Fprintf(os.Stderr, "[DEBUG] %s: Failed to parse profile for %s: %v\n", time.Now().Format("15:04:05.000"), result.profile.FileName, result.err)
			}
			continue
		}
		successCount++

		// 合并相同package的结果
		if existingPkg, exists := pkgMap[result.pkgPath]; exists {
			// 需要智能合并classes，避免重复
			existingPkg.Classes = mergeClasses(existingPkg.Classes, result.pkg.Classes)
		} else {
			pkgMap[result.pkgPath] = result.pkg
		}
	}

	// 汇总输出失败的文件信息
	if len(failedProfiles) > 0 {
		fmt.Fprintf(os.Stderr, "Warning: Failed to parse %d profile(s). ", len(failedProfiles))
		if !enableDebug {
			fmt.Fprintf(os.Stderr, "Set GOCOVER_DEBUG=1 for detailed error information.\n")
		} else {
			fmt.Fprintf(os.Stderr, "See debug output above for details.\n")
		}
	}

	if successCount == 0 {
		fmt.Fprintf(os.Stderr, "Error: No profiles were successfully parsed. Please check:\n")
		fmt.Fprintf(os.Stderr, "1. Are you running from the correct directory?\n")
		fmt.Fprintf(os.Stderr, "2. Do the source files exist?\n")
		fmt.Fprintf(os.Stderr, "3. Is GOPATH set correctly?\n")
		fmt.Fprintf(os.Stderr, "4. Check go.mod file syntax if using modules\n")
		fmt.Fprintf(os.Stderr, "5. Module cache corruption (try: go clean -modcache)\n")
		return fmt.Errorf("no profiles parsed successfully")
	}

	// 将map转为slice并排序以保证输出一致性
	pkgNames := make([]string, 0, len(pkgMap))
	for pkgName := range pkgMap {
		pkgNames = append(pkgNames, pkgName)
	}
	sort.Strings(pkgNames)

	for _, pkgName := range pkgNames {
		pkg := pkgMap[pkgName]
		// 对classes也进行排序
		sort.Slice(pkg.Classes, func(i, j int) bool {
			return pkg.Classes[i].Filename < pkg.Classes[j].Filename
		})
		pkg.LineRate = pkg.HitRate()
		cov.Packages = append(cov.Packages, pkg)
	}

	cov.LinesValid = cov.NumLines()
	cov.LinesCovered = cov.NumLinesWithHits()
	cov.LineRate = cov.HitRate()

	if enableDebug {
		totalDuration := time.Since(startTime)
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Total parseProfiles duration: %v\n", time.Now().Format("15:04:05.000"), totalDuration)
		fmt.Fprintf(os.Stderr, "[DEBUG] %s: Successfully parsed: %d/%d profiles\n", time.Now().Format("15:04:05.000"), successCount, len(profiles))
	}

	return nil
}

// findFileWithCache 使用预加载的目录缓存查找文件
func findFileWithCache(file string, dirCache map[string]string) (string, error) {
	file = strings.TrimPrefix(file, "_")

	// 先尝试直接访问
	if _, err := os.Stat(file); err == nil {
		return file, nil
	}

	// 使用目录缓存
	dir, fileName := filepath.Split(file)
	dir = strings.TrimRight(dir, string(os.PathSeparator))

	if dirPath, ok := dirCache[dir]; ok {
		return filepath.Join(dirPath, fileName), nil
	}

	// 缓存未命中，fallback到原始方法
	return findFile(file)
}

// parseProfileConcurrent 是线程安全的版本，返回一个新的Package而不是修改共享状态
func (cov *Coverage) parseProfileConcurrent(profile *Profile, dirCache map[string]string, enableDebug bool) (*Package, error) {
	var t1, t2, t3, t4 time.Time

	if enableDebug {
		t1 = time.Now()
	}

	fileName := profile.FileName
	absFilePath, err := findFileWithCache(fileName, dirCache)
	if err != nil {
		return nil, err
	}

	if enableDebug {
		t2 = time.Now()
	}

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, absFilePath, nil, 0)
	if err != nil {
		return nil, err
	}

	if enableDebug {
		t3 = time.Now()
	}

	data, err := ioutil.ReadFile(absFilePath)
	if err != nil {
		return nil, err
	}

	if enableDebug {
		t4 = time.Now()
	}

	pkgPath, _ := filepath.Split(fileName)
	pkgPath = strings.TrimRight(pkgPath, string(os.PathSeparator))

	pkg := &Package{Name: pkgPath, Classes: []*Class{}}

	visitor := &fileVisitor{
		fset:     fset,
		fileName: fileName,
		fileData: data,
		classes:  make(map[string]*Class),
		pkg:      pkg,
		profile:  profile,
	}
	ast.Walk(visitor, parsed)
	pkg.LineRate = pkg.HitRate()

	if enableDebug {
		t5 := time.Now()
		fmt.Fprintf(os.Stderr, "[PERF] %s: %s: findFile=%v, parse=%v, readFile=%v, astWalk=%v\n",
			time.Now().Format("15:04:05.000"),
			fileName,
			t2.Sub(t1),
			t3.Sub(t2),
			t4.Sub(t3),
			t5.Sub(t4))
	}

	return pkg, nil
}

func (cov *Coverage) parseProfile(profile *Profile) error {
	fileName := profile.FileName
	absFilePath, err := findFile(fileName)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, absFilePath, nil, 0)
	if err != nil {
		return err
	}
	data, err := ioutil.ReadFile(absFilePath)
	if err != nil {
		return err
	}

	pkgPath, _ := filepath.Split(fileName)
	pkgPath = strings.TrimRight(pkgPath, string(os.PathSeparator))

	var pkg *Package
	for _, p := range cov.Packages {
		if p.Name == pkgPath {
			pkg = p
		}
	}
	if pkg == nil {
		pkg = &Package{Name: pkgPath, Classes: []*Class{}}
		cov.Packages = append(cov.Packages, pkg)
	}
	visitor := &fileVisitor{
		fset:     fset,
		fileName: fileName,
		fileData: data,
		classes:  make(map[string]*Class),
		pkg:      pkg,
		profile:  profile,
	}
	ast.Walk(visitor, parsed)
	pkg.LineRate = pkg.HitRate()
	return nil
}

type fileVisitor struct {
	fset     *token.FileSet
	fileName string
	fileData []byte
	pkg      *Package
	classes  map[string]*Class
	profile  *Profile
}

func (v *fileVisitor) Visit(node ast.Node) ast.Visitor {
	switch n := node.(type) {
	case *ast.FuncDecl:
		class := v.class(n)
		method := v.method(n)
		method.LineRate = method.Lines.HitRate()
		class.Methods = append(class.Methods, method)
		for _, line := range method.Lines {
			class.Lines = append(class.Lines, line)
		}
		class.LineRate = class.Lines.HitRate()
	}
	return v
}

func (v *fileVisitor) method(n *ast.FuncDecl) *Method {
	method := &Method{Name: n.Name.Name}
	method.Lines = []*Line{}

	start := v.fset.Position(n.Pos())
	end := v.fset.Position(n.End())
	startLine := start.Line
	startCol := start.Column
	endLine := end.Line
	endCol := end.Column
	// The blocks are sorted, so we can stop counting as soon as we reach the end of the relevant block.
	for _, b := range v.profile.Blocks {
		if b.StartLine > endLine || (b.StartLine == endLine && b.StartCol >= endCol) {
			// Past the end of the function.
			break
		}
		if b.EndLine < startLine || (b.EndLine == startLine && b.EndCol <= startCol) {
			// Before the beginning of the function
			continue
		}
		for i := b.StartLine; i <= b.EndLine; i++ {
			method.Lines.AddOrUpdateLine(i, int64(b.Count))
		}
	}
	return method
}

func (v *fileVisitor) class(n *ast.FuncDecl) *Class {
	className := v.recvName(n)
	var class *Class = v.classes[className]
	if class == nil {
		class = &Class{Name: className, Filename: v.fileName, Methods: []*Method{}, Lines: []*Line{}}
		v.classes[className] = class
		v.pkg.Classes = append(v.pkg.Classes, class)
	}
	return class
}

func (v *fileVisitor) recvName(n *ast.FuncDecl) string {
	if n.Recv == nil {
		return "-"
	}
	recv := n.Recv.List[0].Type
	start := v.fset.Position(recv.Pos())
	end := v.fset.Position(recv.End())
	name := string(v.fileData[start.Offset:end.Offset])
	return strings.TrimSpace(strings.TrimLeft(name, "*"))
}
