package main

import (
	"crypto/tls"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/joho/godotenv"

	_ "github.com/go-sql-driver/mysql"
)

// کلاینت‌های HTTP با timeout: بدون timeout، یک اتصال stalled می‌تواند
// کل اجرای cron را برای همیشه قفل کند (و اجرای بعدی به‌خاطر lock رد شود).
var (
	pageClient *http.Client
	fileClient *http.Client
)

func initClients() {
	// IRANSEDA_NO_SSL_VERIFY=1 skips TLS cert verification (site cert expired)
	if os.Getenv("IRANSEDA_NO_SSL_VERIFY") == "1" {
		tr := &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
		pageClient = &http.Client{Timeout: 60 * time.Second, Transport: tr}
		fileClient = &http.Client{Timeout: 60 * time.Second, Transport: tr}
	} else {
		pageClient = &http.Client{Timeout: 60 * time.Second}
		fileClient = &http.Client{Timeout: 60 * time.Second}
	}
}

func main() {
	// بارگذاری متغیرهای محیطی از .env
	err := godotenv.Load()
	if err != nil {
		fmt.Println("Error loading .env file:", err)
		return
	}
	initClients()

	// گرفتن کانکشن‌استرینگ از .env
	connStr := os.Getenv("MYSQL_CONN")
	if connStr == "" {
		fmt.Println("MYSQL_CONN not found in .env")
		return
	}

	// محدودیت تعداد دانلود در هر اجرا (برای جلوگیری از rate-limit؛ 0 = بدون محدودیت)
	maxDownloads := 0
	if v := os.Getenv("MAX_DOWNLOADS"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil {
			maxDownloads = n
		}
	}
	// تأخیر بین هر دانلود (ثانیه؛ پیش‌فرض 0)
	delaySec := 0
	if v := os.Getenv("DOWNLOAD_DELAY"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil {
			delaySec = n
		}
	}

	// اتصال به دیتابیس
	db, err := sql.Open("mysql", connStr)
	if err != nil {
		fmt.Println("Error connecting to database:", err)
		return
	}
	defer db.Close()

	// دریافت لینک‌ها و وضعیت دانلود از دیتابیس
	// ORDER BY id DESC: از جدیدترین شروع می‌کنیم تا محتوای تازه (که قابل
	// دانلود است) اول مصرف شود و صف قدیمی/مردود پشت سر بماند.
	rows, err := db.Query("SELECT id, link, is_downloaded FROM radio_program_sessions ORDER BY id DESC")
	if err != nil {
		fmt.Println("Error fetching data from database:", err)
		return
	}
	defer rows.Close()

	downloadedThisRun := 0
	// consecutive download failures: stop early when the upstream CDN is down
	// (previously a downed headend made one run hang for hours)
	failStreak := 0
	const maxFailStreak = 5
	// خواندن لینک‌ها و دانلود فایل‌های جدید
	for rows.Next() {
		var id int
		var link string
		var isDownloaded int
		if err := rows.Scan(&id, &link, &isDownloaded); err != nil {
			fmt.Println("Error scanning row:", err)
			continue
		}

		if isDownloaded == 0 { // فقط فایل‌هایی که دانلود نشده‌اند
			// رسیدن به سقف دانلود این اجرا
			if maxDownloads > 0 && downloadedThisRun >= maxDownloads {
				fmt.Printf("Reached MAX_DOWNLOADS=%d for this run, stopping.\n", maxDownloads)
				return
			}
			// اصلاح لینک
			link = strings.Replace(link, "..", "", 1)
			originalLink := "https://radio.iranseda.ir" + link
			fmt.Println("Original Link:", originalLink)

			// استخراج لینک دانلود
			downloadURL := extractDownloadLinkAndFilename(originalLink)
			if downloadURL == "" {
				fmt.Println("Error: Unable to extract download link")
				continue
			}

			// دانلود فایل
			filename := downloadFile(downloadURL)
			if filename == "" {
				fmt.Println("Download failed, skipping DB update for this session.")
				failStreak++
				if failStreak >= maxFailStreak {
					fmt.Printf("Aborting download phase: %d consecutive failures (upstream likely down); resuming next run.\n", failStreak)
					return
				}
				continue
			}
			failStreak = 0

			// ذخیره نام فایل در بانک اطلاعاتی
			saveDownloadedFile(db, id, filename)

			// بروزرسانی وضعیت دانلود در دیتابیس
			_, err = db.Exec("UPDATE radio_program_sessions SET is_downloaded = 1 WHERE link = ?", link)
			if err != nil {
				fmt.Println("Error updating download status in database:", err)
			} else {
				downloadedThisRun++
				fmt.Println("File marked as downloaded in database.")
			}

			// تأخیر بین دانلودها برای جلوگیری از فشار به سرور سایت
			if delaySec > 0 {
				time.Sleep(time.Duration(delaySec) * time.Second)
			}
		} else {
			fmt.Println("File already downloaded:", link)
		}
	}

	if err := rows.Err(); err != nil {
		fmt.Println("Error iterating rows:", err)
	}
}

// تابع استخراج لینک دانلود از صفحه HTML
func extractDownloadLinkAndFilename(url string) string {
	// درخواست HTML صفحه (با timeout تا run قفل نشود)
	res, err := pageClient.Get(url)
	if err != nil {
		fmt.Println("Error fetching the page:", err)
		return ""
	}
	defer res.Body.Close()

	// بارگذاری محتوای صفحه
	doc, err := goquery.NewDocumentFromReader(res.Body)
	if err != nil {
		fmt.Println("Error parsing the page:", err)
		return ""
	}

	// استخراج لینک دانلود از تگ <a> با کلاس col-plus page-loding
	downloadURL := ""
	doc.Find("a.col-plus.page-loding").Each(func(i int, s *goquery.Selection) {
		downloadURL, _ = s.Attr("href")
	})

	return downloadURL
}

// تابع دانلود فایل
func downloadFile(url string) string {
	// ارسال درخواست برای دریافت فایل (با timeout تا run قفل نشود)
	response, err := fileClient.Get(url)
	if err != nil {
		fmt.Println("Error while downloading:", err)
		return ""
	}
	defer response.Body.Close()

	// بررسی وضعیت پاسخ
	if response.StatusCode != http.StatusOK {
		fmt.Println("Error: failed to download file, status code:", response.StatusCode)
		return ""
	}

	// استخراج نام فایل از هدر Content-Disposition
	filename := "default_filename.mp3"
	if disposition := response.Header.Get("Content-Disposition"); disposition != "" {
		if strings.Contains(disposition, "filename=") {
			start := strings.Index(disposition, "filename=") + len("filename=")
			end := strings.Index(disposition[start:], ";")
			if end == -1 {
				end = len(disposition)
			} else {
				end += start
			}
			// جایگزینی کاراکترهای نامناسب
			filename = strings.ReplaceAll(strings.ReplaceAll(strings.Trim(strings.TrimSpace(disposition[start:end]), "\""), "/", "-"), ":", "-")
		}
	}

	// ایجاد پوشه "downloads" در صورتی که وجود نداشته باشد
	downloadFolder := "./downloads/"
	os.MkdirAll(downloadFolder, os.ModePerm)

	// ذخیره فایل در پوشه "downloads"
	filepath := downloadFolder + filename
	outFile, err := os.Create(filepath)
	if err != nil {
		fmt.Println("Error while creating file:", err)
		return ""
	}
	defer outFile.Close()

	// کپی کردن محتوا از response.Body به فایل
	_, err = io.Copy(outFile, response.Body)
	if err != nil {
		outFile.Close()
		// دانلود ناقص/تعقیب‌شده: فایل‌بریده را پاک می‌کنیم تا media خراب
		// در downloads/ نماند (worker هر فایلی >100KB را معتبر می‌شمرد).
		os.Remove(filepath)
		fmt.Println("Error while saving file (partial file removed):", err)
		return ""
	}

	fmt.Printf("File downloaded successfully as %s!\n", filename)
	return filename
}

// ذخیره نام فایل و وضعیت در بانک اطلاعاتی
// پس از دانلود موفق، status را روی pending_transcribe می‌گذاریم تا worker
// Whisper (که فقط pending_transcribe را می‌خواند) فایل را ترنسکریپت کند.
// بدون این، فایل دانلود می‌شد اما هیچ‌گاه وارد صف ترنسکریپت نمی‌شد.
func saveDownloadedFile(db *sql.DB, id int, filename string) {
	_, err := db.Exec("UPDATE radio_program_sessions SET filename = ?, is_downloaded = 1, status = 'pending_transcribe', last_error = NULL WHERE id = ?", filename, id)
	if err != nil {
		fmt.Println("Error saving filename to database:", err)
	}
}

